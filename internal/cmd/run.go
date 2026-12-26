package cmd

import (
	"context"
	"database/sql"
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
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sync/errgroup"
)

// RuntimeConfig is the resolved CLI/environment configuration shared by all
// subcommands. Background sync cadence (SyncInterval/TokenRefreshInterval)
// is only consumed by `temporal schedule apply`; the worker itself is driven
// entirely by Temporal schedules (PLAN.md §4).
type RuntimeConfig struct {
	DatabaseURL          string
	MCPPort              int
	MetricsPort          int
	SyncInterval         time.Duration
	TokenRefreshInterval time.Duration
}

// Serve runs the MCP server (HTTP/SSE or stdio) against the configured
// Postgres database. It never syncs: background work runs under Temporal
// (PLAN.md §4), so the serve path is read-only and stateless.
func Serve(cfg *RuntimeConfig) error {
	ctx, cancel := signalContext()
	defer cancel()

	sqlDB, err := openDatabase(ctx, cfg)
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	if err := db.EnsureSchemaCurrent(ctx, sqlDB); err != nil {
		return err
	}

	srv := server.New(db.New(sqlDB))
	if cfg.MCPPort > 0 {
		return runHTTPServer(ctx, srv.MCPServer(), cfg.MCPPort, cfg.MetricsPort)
	}
	logging.Logger.Info().Msg("MCP server running via stdio")
	return srv.Run(ctx)
}

// MigrateUp applies pending schema migrations and exits. It is the only role
// that changes the schema; in-cluster it runs as the Helm pre-install /
// pre-upgrade hook Job before serve and worker roll.
func MigrateUp(cfg *RuntimeConfig) error {
	ctx, cancel := signalContext()
	defer cancel()

	sqlDB, err := openDatabase(ctx, cfg)
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	if err := db.Migrate(ctx, sqlDB); err != nil {
		return err
	}
	logging.Logger.Info().Msg("migrations applied")
	return nil
}

// openDatabase resolves the Postgres connection string (projected secret
// file / STRAVA_MCP_DATABASE_URL first, then the --database-url flag) and
// opens the pool, optionally running goose migrations. Postgres is the only
// supported engine (PLAN.md §2); a missing URL fails fast with an actionable
// message instead of silently opening a local database (§3.1).
func openDatabase(ctx context.Context, cfg *RuntimeConfig) (*sql.DB, error) {
	databaseURL := resolveSetting("STRAVA_MCP_DATABASE_URL")
	if databaseURL == "" {
		databaseURL = cfg.DatabaseURL
	}

	logging.Logger.Info().
		Int("mcp_port", cfg.MCPPort).
		Int("metrics_port", cfg.MetricsPort).
		Msg("starting strava-mcp")

	sqlDB, err := db.Open(ctx, databaseURL)
	if err != nil {
		observability.DatabaseOpen.WithLabelValues("postgres").Set(0)
		return nil, err
	}
	observability.DatabaseOpen.WithLabelValues("postgres").Set(1)
	return sqlDB, nil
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
	// to the database so the token-rotation workflow can rotate it in
	// place. The chart supplies the full five-key set from the pre-created
	// auth Secret.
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

// envInt64OrDefault parses an int64 environment variable, returning the
// fallback when unset or malformed.
func envInt64OrDefault(name string, fallback int64) int64 {
	if value := os.Getenv(name); value != "" {
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}
