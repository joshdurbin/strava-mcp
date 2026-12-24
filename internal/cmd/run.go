package cmd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/auth"
	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/logging"
	"github.com/joshdurbin/strava-mcp/internal/observability"
	"github.com/joshdurbin/strava-mcp/internal/server"
	"github.com/joshdurbin/strava-mcp/internal/store"
	"github.com/joshdurbin/strava-mcp/internal/workers"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sync/errgroup"
)

type RuntimeConfig struct {
	DBPath               string
	DBDriver             string
	DatabaseURL          string
	MCPPort              int
	MetricsPort          int
	SyncInterval         time.Duration
	TokenRefreshInterval time.Duration
	NoSync               bool
	SkipMigrations       bool
}

func Run(cfg *RuntimeConfig) error {
	ctx, cancel := signalContext()
	defer cancel()

	appStore, err := openConfiguredStore(ctx, cfg, true)
	if err != nil {
		return err
	}
	defer appStore.SQL.Close()

	workers.LogDatabaseStats(ctx, appStore.Queries)

	g, gCtx := errgroup.WithContext(ctx)
	if !cfg.NoSync {
		if err := startSyncWorkers(ctx, g, gCtx, appStore.Queries, cfg, true); err != nil {
			return err
		}
	} else {
		logging.Logger.Info().Msg("running in offline mode (--no-sync), skipping Strava API sync")
	}

	serverErr := ServeWithStore(ctx, appStore.Queries, cfg)

	if !cfg.NoSync {
		logging.Logger.Info().Msg("waiting for workers to shut down")
		if err := g.Wait(); err != nil {
			logging.Logger.Warn().Err(err).Msg("worker error during shutdown")
		}
	}

	return serverErr
}

func Serve(cfg *RuntimeConfig) error {
	ctx, cancel := signalContext()
	defer cancel()

	appStore, err := openConfiguredStore(ctx, cfg, true)
	if err != nil {
		return err
	}
	defer appStore.SQL.Close()

	workers.LogDatabaseStats(ctx, appStore.Queries)
	return ServeWithStore(ctx, appStore.Queries, cfg)
}

func ServeWithStore(ctx context.Context, queries *db.Queries, cfg *RuntimeConfig) error {
	srv := server.New(queries)
	if cfg.MCPPort > 0 {
		return runHTTPServer(ctx, srv.MCPServer(), cfg.MCPPort, cfg.MetricsPort)
	}
	logging.Logger.Info().Msg("MCP server running via stdio")
	return srv.Run(ctx)
}

func Sync(cfg *RuntimeConfig) error {
	ctx, cancel := signalContext()
	defer cancel()

	appStore, err := openConfiguredStore(ctx, cfg, true)
	if err != nil {
		return err
	}
	defer appStore.SQL.Close()

	g, gCtx := errgroup.WithContext(ctx)
	if err := startSyncWorkers(ctx, g, gCtx, appStore.Queries, cfg, false); err != nil {
		return err
	}

	return g.Wait()
}

func SyncOnce(cfg *RuntimeConfig) error {
	ctx, cancel := signalContext()
	defer cancel()

	appStore, err := openConfiguredStore(ctx, cfg, true)
	if err != nil {
		return err
	}
	defer appStore.SQL.Close()

	storage := auth.NewStorage(appStore.Queries)
	accessToken, err := ensureAuthenticated(storage)
	if err != nil {
		return fmt.Errorf("authentication: %w", err)
	}

	return workers.SyncOnce(ctx, appStore.Queries, accessToken)
}

func MigrateUp(cfg *RuntimeConfig) error {
	ctx, cancel := signalContext()
	defer cancel()

	appStore, err := openConfiguredStore(ctx, cfg, true)
	if err != nil {
		return err
	}
	return appStore.SQL.Close()
}

func startSyncWorkers(ctx context.Context, g *errgroup.Group, gCtx context.Context, queries *db.Queries, cfg *RuntimeConfig, initialSync bool) error {
	storage := auth.NewStorage(queries)
	accessToken, err := ensureAuthenticated(storage)
	if err != nil {
		return fmt.Errorf("authentication: %w", err)
	}

	if initialSync {
		if err := workers.SyncOnce(ctx, queries, accessToken); err != nil {
			logging.Logger.Warn().Err(err).Msg("initial sync failed")
		}
		workers.LogDatabaseStats(ctx, queries)
	}

	tokenRefresher := workers.NewTokenRefresher(storage, cfg.TokenRefreshInterval)
	g.Go(func() error {
		tokenRefresher.Run(gCtx)
		return nil
	})

	activitySyncer := workers.NewActivitySyncer(queries, storage, cfg.SyncInterval)
	g.Go(func() error {
		activitySyncer.Run(gCtx)
		return nil
	})

	zoneSyncer := workers.NewZoneSyncer(queries, storage, cfg.SyncInterval)
	g.Go(func() error {
		zoneSyncer.Run(gCtx)
		return nil
	})

	return nil
}

func openConfiguredStore(ctx context.Context, cfg *RuntimeConfig, migrations bool) (*store.Store, error) {
	driver := envOrDefault("STRAVA_MCP_DATABASE_DRIVER", cfg.DBDriver)
	if driver == "" {
		driver = store.DriverSQLite
	}

	databaseURL := resolveSetting("STRAVA_MCP_DATABASE_URL")
	if databaseURL == "" {
		databaseURL = cfg.DatabaseURL
	}
	sqlitePath := envOrDefault("STRAVA_MCP_DB_PATH", cfg.DBPath)

	// The production serve/worker paths run on Postgres (the chart passes
	// --db-driver=postgres plus STRAVA_MCP_DATABASE_URL from the Secret).
	// Fail fast with an actionable message instead of surfacing a driver
	// error later, and never fall back to the local SQLite default — a
	// misconfigured deployment must not silently open an empty local
	// database (PLAN.md §3.1).
	if driver == store.DriverPostgres && databaseURL == "" {
		return nil, fmt.Errorf("--db-driver=postgres requires a Postgres connection string: set --database-url or the STRAVA_MCP_DATABASE_URL environment variable")
	}

	logging.Logger.Info().
		Str("database_driver", driver).
		Str("sqlite_path", sqlitePath).
		Bool("migrations", migrations && !cfg.SkipMigrations).
		Int("mcp_port", cfg.MCPPort).
		Int("metrics_port", cfg.MetricsPort).
		Msg("starting strava-mcp")

	appStore, err := store.Open(ctx, store.Config{
		Driver:      driver,
		SQLitePath:  sqlitePath,
		DatabaseURL: databaseURL,
		Migrations:  migrations && !cfg.SkipMigrations,
	})
	if err != nil {
		observability.DatabaseOpen.WithLabelValues(driver).Set(0)
		return nil, err
	}
	observability.DatabaseOpen.WithLabelValues(driver).Set(1)
	return appStore, nil
}

func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigChan
		logging.Logger.Info().Str("signal", sig.String()).Msg("received shutdown signal")
		cancel()
	}()
	return ctx, cancel
}

// ensureAuthenticated guarantees a usable Strava token set for the sync
// workers. The serve/worker paths are strictly non-interactive
// (PLAN.md §3.1): auth comes from the pre-created STRAVA_* environment
// (the auth Secret, wired via envFrom) or from the database — populated
// by the workstation-only `auth bootstrap` command. When neither source
// yields usable credentials the process fails fast with an actionable
// error; there is no browser flow and no stdin prompting here.
func ensureAuthenticated(storage *auth.Storage) (string, error) {
	log := logging.Logger

	// 1. Environment-provided token set takes precedence and is persisted
	// to the database so TokenRefresher can rotate it in place. The chart
	// supplies the full five-key set from the pre-created auth Secret.
	if envTokens, ok, err := tokensFromSecrets(); err != nil {
		return "", err
	} else if ok {
		clientConfig, err := loadClientConfig(storage)
		if err != nil {
			return "", fmt.Errorf("STRAVA_ACCESS_TOKEN/STRAVA_REFRESH_TOKEN/STRAVA_TOKEN_EXPIRES_AT are set but no client credentials are available: %w", err)
		}
		if err := storage.SaveFullConfig(clientConfig.ClientID, clientConfig.ClientSecret, envTokens); err != nil {
			return "", fmt.Errorf("saving env-provided tokens: %w", err)
		}
		log.Info().Msg("using tokens from STRAVA_* secret settings")
		return envTokens.AccessToken, nil
	}

	// 2. Existing database credentials (set by `auth bootstrap` or an
	// earlier env-token boot; GetValidAccessToken refreshes if expired).
	accessToken, err := storage.GetValidAccessToken()
	if err == nil {
		log.Info().Msg("using existing authentication")
		return accessToken, nil
	}
	log.Info().Err(err).Msg("no valid authentication available")

	return "", fmt.Errorf("not authenticated: run 'strava-mcp auth bootstrap' on a workstation, or provide STRAVA_CLIENT_ID, STRAVA_CLIENT_SECRET, STRAVA_ACCESS_TOKEN, STRAVA_REFRESH_TOKEN and STRAVA_TOKEN_EXPIRES_AT in the environment (the chart wires these from the pre-created auth Secret)")
}

// loadClientConfig resolves Strava API client credentials from the
// environment first, then the database.
func loadClientConfig(storage *auth.Storage) (*auth.ClientConfig, error) {
	if cc, err := clientConfigFromSecrets(); err == nil {
		return cc, nil
	}
	return storage.LoadClientConfig()
}

func clientConfigFromSecrets() (*auth.ClientConfig, error) {
	clientID := resolveSetting("STRAVA_CLIENT_ID")
	clientSecret := resolveSetting("STRAVA_CLIENT_SECRET")
	if clientID == "" || clientSecret == "" {
		return nil, fmt.Errorf("STRAVA_CLIENT_ID and STRAVA_CLIENT_SECRET are required (environment or secret files)")
	}
	return &auth.ClientConfig{ClientID: clientID, ClientSecret: clientSecret}, nil
}

func tokensFromSecrets() (*auth.TokenResponse, bool, error) {
	accessToken := resolveSetting("STRAVA_ACCESS_TOKEN")
	refreshToken := resolveSetting("STRAVA_REFRESH_TOKEN")
	expiresAtRaw := resolveSetting("STRAVA_TOKEN_EXPIRES_AT")
	if accessToken == "" && refreshToken == "" && expiresAtRaw == "" {
		return nil, false, nil
	}
	if accessToken == "" || refreshToken == "" || expiresAtRaw == "" {
		return nil, false, fmt.Errorf("STRAVA_ACCESS_TOKEN, STRAVA_REFRESH_TOKEN, and STRAVA_TOKEN_EXPIRES_AT must be set together (environment or secret files)")
	}
	expiresAt, err := strconv.ParseInt(expiresAtRaw, 10, 64)
	if err != nil {
		return nil, false, fmt.Errorf("parsing STRAVA_TOKEN_EXPIRES_AT: %w", err)
	}
	return &auth.TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    expiresAt,
		TokenType:    "Bearer",
	}, true, nil
}

func runHTTPServer(ctx context.Context, mcpServer *mcp.Server, port, metricsPort int) error {
	handler := mcp.NewSSEHandler(func(r *http.Request) *mcp.Server {
		return mcpServer
	}, nil)

	mux := http.NewServeMux()
	mux.Handle("/", observability.InstrumentHandler("mcp", handler))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	if metricsPort == 0 {
		mux.Handle("/metrics", observability.InstrumentHandler("metrics", promhttp.Handler()))
	}

	mainServer := &http.Server{
		Addr:    fmt.Sprintf(":%d", port),
		Handler: mux,
	}

	g, gCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		logging.Logger.Info().Str("address", mainServer.Addr).Msg("MCP HTTP server started")
		if err := mainServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	})

	var metricsServer *http.Server
	if metricsPort > 0 {
		metricsMux := http.NewServeMux()
		metricsMux.Handle("/metrics", observability.InstrumentHandler("metrics", promhttp.Handler()))
		metricsServer = &http.Server{
			Addr:    fmt.Sprintf(":%d", metricsPort),
			Handler: metricsMux,
		}
		g.Go(func() error {
			logging.Logger.Info().Str("address", metricsServer.Addr).Msg("metrics HTTP server started")
			if err := metricsServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				return err
			}
			return nil
		})
	}

	g.Go(func() error {
		<-gCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if metricsServer != nil {
			_ = metricsServer.Shutdown(shutdownCtx)
		}
		return mainServer.Shutdown(shutdownCtx)
	})

	return g.Wait()
}

// startMetricsServer serves /metrics and /healthz on port and returns a
// shutdown func. The listener is created synchronously so a bind failure
// fails startup fast. Used by the Temporal worker (PLAN.md §5.3); the serve
// path keeps its own errgroup-managed metrics server in runHTTPServer.
func startMetricsServer(port int) (func(), error) {
	if port <= 0 {
		return func() {}, nil
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", observability.InstrumentHandler("metrics", promhttp.Handler()))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, fmt.Errorf("listening on metrics port %d: %w", port, err)
	}
	srv := &http.Server{Handler: mux}
	go func() {
		logging.Logger.Info().Int("port", port).Msg("metrics HTTP server started")
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logging.Logger.Error().Err(err).Msg("metrics HTTP server stopped")
		}
	}()
	return func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}, nil
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
