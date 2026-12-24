package cmd

import (
	"fmt"
	"os"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/logging"
	"github.com/joshdurbin/strava-mcp/internal/store"
	"github.com/spf13/cobra"
)

var (
	verbosity            int
	dbPath               string
	dbDriver             string
	databaseURL          string
	mcpPort              int
	metricsPort          int
	syncInterval         time.Duration
	tokenRefreshInterval time.Duration
	noSync               bool
	skipMigrations       bool
)

var rootCmd = &cobra.Command{
	Use:   "strava-mcp",
	Short: "Strava MCP Server - expose your Strava activities via Model Context Protocol",
	Long: `Strava MCP Server syncs your Strava activities to a database
and exposes them via the Model Context Protocol (MCP) for AI assistants.`,
	SilenceUsage:  true,
	SilenceErrors: true,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		logging.Setup(logging.Level(verbosity))
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		return Run(runtimeConfig())
	},
}

func init() {
	rootCmd.PersistentFlags().CountVarP(&verbosity, "verbose", "v", "increase verbosity (-v for debug, -vv for trace with HTTP headers)")
	rootCmd.PersistentFlags().StringVar(&dbPath, "db", "strava_activities.db", "path to SQLite database file")
	rootCmd.PersistentFlags().StringVar(&dbDriver, "db-driver", store.DriverSQLite, "database driver: sqlite or postgres")
	rootCmd.PersistentFlags().StringVar(&databaseURL, "database-url", "", "Postgres database URL (dev only; in-cluster prefer the projected secret file or STRAVA_MCP_DATABASE_URL)")
	rootCmd.PersistentFlags().IntVarP(&mcpPort, "port", "p", 8080, "MCP server port (0 for stdio mode)")
	rootCmd.PersistentFlags().IntVar(&metricsPort, "metrics-port", 0, "Prometheus metrics port (0 serves /metrics on MCP port)")
	rootCmd.PersistentFlags().DurationVar(&syncInterval, "sync-interval", 15*time.Minute, "interval between activity syncs")
	rootCmd.PersistentFlags().DurationVar(&tokenRefreshInterval, "token-refresh-interval", 30*time.Minute, "interval between token refresh checks")
	rootCmd.PersistentFlags().BoolVar(&noSync, "no-sync", false, "run MCP server only without Strava API sync")
	rootCmd.PersistentFlags().BoolVar(&skipMigrations, "skip-migrations", false, "skip database migrations on startup")

	rootCmd.AddCommand(&cobra.Command{
		Use:   "serve",
		Short: "Run the MCP HTTP/stdio server without Strava sync workers",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := runtimeConfig()
			cfg.NoSync = true
			return Serve(cfg)
		},
	})

	rootCmd.AddCommand(&cobra.Command{
		Use:   "sync",
		Short: "Run Strava token refresh, activity sync, and zone sync workers",
		RunE: func(cmd *cobra.Command, args []string) error {
			return Sync(runtimeConfig())
		},
	})

	rootCmd.AddCommand(&cobra.Command{
		Use:   "sync-once",
		Short: "Run one Strava activity sync and exit",
		RunE: func(cmd *cobra.Command, args []string) error {
			return SyncOnce(runtimeConfig())
		},
	})

	migrateCmd := &cobra.Command{
		Use:   "migrate",
		Short: "Run database migrations and data movement tasks",
	}
	migrateCmd.AddCommand(&cobra.Command{
		Use:   "up",
		Short: "Apply schema migrations",
		RunE: func(cmd *cobra.Command, args []string) error {
			return MigrateUp(runtimeConfig())
		},
	})
	migrateCmd.AddCommand(sqliteToPostgresCmd())
	rootCmd.AddCommand(migrateCmd)

	rootCmd.AddCommand(temporalCmd())

	authCmd := &cobra.Command{
		Use:   "auth",
		Short: "Workstation-only authentication helpers",
	}
	authCmd.AddCommand(authBootstrapCmd())
	rootCmd.AddCommand(authCmd)
}

func runtimeConfig() *RuntimeConfig {
	return &RuntimeConfig{
		DBPath:               dbPath,
		DBDriver:             dbDriver,
		DatabaseURL:          databaseURL,
		MCPPort:              mcpPort,
		MetricsPort:          metricsPort,
		SyncInterval:         syncInterval,
		TokenRefreshInterval: tokenRefreshInterval,
		NoSync:               noSync,
		SkipMigrations:       skipMigrations,
	}
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
