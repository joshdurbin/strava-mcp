package cmd

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/auth"
	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/logging"
	"github.com/joshdurbin/strava-mcp/internal/observability"
	"github.com/joshdurbin/strava-mcp/internal/server"
	"github.com/joshdurbin/strava-mcp/internal/store"
	"github.com/joshdurbin/strava-mcp/internal/strava"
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
	ForceReauth          bool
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
	accessToken, err := ensureAuthenticated(ctx, storage, cfg)
	if err != nil {
		return fmt.Errorf("authentication: %w", err)
	}

	return workers.SyncOnce(ctx, appStore.Queries, accessToken, strava.DefaultRetryConfig())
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
	accessToken, err := ensureAuthenticated(ctx, storage, cfg)
	if err != nil {
		return fmt.Errorf("authentication: %w", err)
	}

	retryConfig := strava.DefaultRetryConfig()

	if initialSync {
		if err := workers.SyncOnce(ctx, queries, accessToken, retryConfig); err != nil {
			logging.Logger.Warn().Err(err).Msg("initial sync failed")
		}
		workers.LogDatabaseStats(ctx, queries)
	}

	tokenRefresher := workers.NewTokenRefresher(storage, cfg.TokenRefreshInterval)
	g.Go(func() error {
		tokenRefresher.Run(gCtx)
		return nil
	})

	activitySyncer := workers.NewActivitySyncer(queries, storage, cfg.SyncInterval, retryConfig)
	g.Go(func() error {
		activitySyncer.Run(gCtx)
		return nil
	})

	zoneSyncer := workers.NewZoneSyncer(queries, storage, cfg.SyncInterval, retryConfig)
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

	databaseURL := envOrDefault("STRAVA_MCP_DATABASE_URL", cfg.DatabaseURL)
	sqlitePath := envOrDefault("STRAVA_MCP_DB_PATH", cfg.DBPath)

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

func ensureAuthenticated(ctx context.Context, storage *auth.Storage, cfg *RuntimeConfig) (string, error) {
	log := logging.Logger

	if cfg.ForceReauth {
		log.Info().Msg("force re-authentication requested, clearing existing credentials and tokens")
		if err := storage.DeleteTokens(); err != nil {
			log.Debug().Err(err).Msg("failed to delete existing auth config")
		}
	}

	clientConfig, err := storage.LoadClientConfig()
	if err != nil || cfg.ForceReauth {
		clientConfig, err = clientConfigFromEnv()
		if err != nil {
			clientConfig, err = promptForCredentials()
			if err != nil {
				return "", fmt.Errorf("getting credentials: %w", err)
			}
		}
	}

	if envTokens, ok, err := tokensFromEnv(); err != nil {
		return "", err
	} else if ok {
		if err := storage.SaveFullConfig(clientConfig.ClientID, clientConfig.ClientSecret, envTokens); err != nil {
			return "", fmt.Errorf("saving env-provided tokens: %w", err)
		}
		return envTokens.AccessToken, nil
	}

	if !cfg.ForceReauth {
		accessToken, err := storage.GetValidAccessToken()
		if err == nil {
			log.Info().Msg("using existing authentication")
			return accessToken, nil
		}
		if strings.Contains(err.Error(), "refreshing token") {
			log.Warn().Err(err).Msg("token refresh failed, re-authentication required")
		} else {
			log.Info().Err(err).Msg("no valid authentication found")
		}
	}

	if isNonInteractive() {
		return "", fmt.Errorf("not authenticated and no complete STRAVA_* token set was provided")
	}
	return runOAuthFlow(ctx, storage, clientConfig)
}

func clientConfigFromEnv() (*auth.ClientConfig, error) {
	clientID := os.Getenv("STRAVA_CLIENT_ID")
	clientSecret := os.Getenv("STRAVA_CLIENT_SECRET")
	if clientID == "" || clientSecret == "" {
		return nil, fmt.Errorf("STRAVA_CLIENT_ID and STRAVA_CLIENT_SECRET are required")
	}
	return &auth.ClientConfig{ClientID: clientID, ClientSecret: clientSecret}, nil
}

func tokensFromEnv() (*auth.TokenResponse, bool, error) {
	accessToken := os.Getenv("STRAVA_ACCESS_TOKEN")
	refreshToken := os.Getenv("STRAVA_REFRESH_TOKEN")
	expiresAtRaw := os.Getenv("STRAVA_TOKEN_EXPIRES_AT")
	if accessToken == "" && refreshToken == "" && expiresAtRaw == "" {
		return nil, false, nil
	}
	if accessToken == "" || refreshToken == "" || expiresAtRaw == "" {
		return nil, false, fmt.Errorf("STRAVA_ACCESS_TOKEN, STRAVA_REFRESH_TOKEN, and STRAVA_TOKEN_EXPIRES_AT must be set together")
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

func isNonInteractive() bool {
	info, err := os.Stdin.Stat()
	return err == nil && (info.Mode()&os.ModeCharDevice) == 0
}

func promptForCredentials() (*auth.ClientConfig, error) {
	reader := bufio.NewReader(os.Stdin)

	fmt.Println("\n=== Strava API Credentials Required ===")
	fmt.Println("Get your API credentials from: https://www.strava.com/settings/api")
	fmt.Println()

	fmt.Print("Enter your Client ID: ")
	clientID, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading client ID: %w", err)
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, fmt.Errorf("client ID is required")
	}

	fmt.Print("Enter your Client Secret: ")
	clientSecret, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading client secret: %w", err)
	}
	clientSecret = strings.TrimSpace(clientSecret)
	if clientSecret == "" {
		return nil, fmt.Errorf("client secret is required")
	}

	return &auth.ClientConfig{ClientID: clientID, ClientSecret: clientSecret}, nil
}

func runOAuthFlow(ctx context.Context, storage *auth.Storage, clientConfig *auth.ClientConfig) (string, error) {
	log := logging.Logger

	fmt.Println("\n=== Strava Authentication Required ===")
	fmt.Println("A browser window will open for you to authorize this application.")
	fmt.Println("Press Enter to continue...")

	reader := bufio.NewReader(os.Stdin)
	_, _ = reader.ReadString('\n')

	tokens, err := auth.Authenticate(ctx, clientConfig.ClientID, clientConfig.ClientSecret)
	if err != nil {
		return "", fmt.Errorf("OAuth flow failed: %w", err)
	}

	log.Info().
		Str("expires_at", time.Unix(tokens.ExpiresAt, 0).Format(time.RFC3339)).
		Msg("OAuth authentication successful")

	if err := storage.SaveFullConfig(clientConfig.ClientID, clientConfig.ClientSecret, tokens); err != nil {
		return "", fmt.Errorf("saving tokens: %w", err)
	}

	fmt.Printf("\nAuthentication successful! Token expires: %s\n\n", time.Unix(tokens.ExpiresAt, 0).Format(time.RFC1123))
	return tokens.AccessToken, nil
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

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
