package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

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
// entirely by Temporal schedules (ADR 0002).
type RuntimeConfig struct {
	DatabaseURL          string
	MCPPort              int
	MetricsPort          int
	SyncInterval         time.Duration
	TokenRefreshInterval time.Duration
}

// Serve runs the MCP server (HTTP/SSE or stdio) against the configured
// Postgres database. It never syncs: background work runs under Temporal
// (ADR 0002), so the serve path is read-only and stateless.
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
// supported engine (ADR 0001); a missing URL fails fast with an actionable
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

func runHTTPServer(ctx context.Context, mcpServer *mcp.Server, port, metricsPort int) error {
	handler := mcp.NewSSEHandler(func(r *http.Request) *mcp.Server {
		return mcpServer
	}, nil)

	// Streamable HTTP at /mcp is what the cluster's MCP gateway federates. It is
	// stateless: the server is read-only and never asks the client anything, so
	// any replica can answer any request (no session affinity needed).
	streamable := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return mcpServer
	}, &mcp.StreamableHTTPOptions{Stateless: true})

	mux := http.NewServeMux()
	mux.Handle("/mcp", observability.InstrumentHandler("mcp", streamable))
	// Legacy HTTP+SSE transport for older clients.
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
		if err := mainServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
			if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
// fails startup fast. Used by the Temporal worker (ADR 0007); the serve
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
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
