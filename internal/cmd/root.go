package cmd

import (
	"fmt"
	"os"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/logging"
	"github.com/spf13/cobra"
)

var (
	verbosity            int
	databaseURL          string
	mcpPort              int
	metricsPort          int
	syncInterval         time.Duration
	tokenRefreshInterval time.Duration
	skipMigrations       bool
)

var rootCmd = &cobra.Command{
	Use:   "strava-mcp",
	Short: "Strava MCP Server - expose your Strava activities via Model Context Protocol",
	Long: `Strava MCP Server exposes your Strava activities, synced to Postgres
by Temporal workflows, via the Model Context Protocol (MCP) for AI
assistants.`,
	SilenceUsage:  true,
	SilenceErrors: true,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		logging.Setup(logging.Level(verbosity))
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		return Serve(runtimeConfig())
	},
}

func init() {
	rootCmd.PersistentFlags().CountVarP(&verbosity, "verbose", "v", "increase verbosity (-v for debug, -vv for trace with HTTP headers)")
	rootCmd.PersistentFlags().StringVar(&databaseURL, "database-url", "", "Postgres database URL (prefer the projected secret file or STRAVA_MCP_DATABASE_URL; the flag is for local development)")
	rootCmd.PersistentFlags().IntVarP(&mcpPort, "port", "p", 8080, "MCP server port (0 for stdio mode)")
	rootCmd.PersistentFlags().IntVar(&metricsPort, "metrics-port", 0, "Prometheus metrics port (0 serves /metrics on MCP port)")
	rootCmd.PersistentFlags().DurationVar(&syncInterval, "sync-interval", 15*time.Minute, "activity delta-sync interval consumed by `temporal schedule apply`")
	rootCmd.PersistentFlags().DurationVar(&tokenRefreshInterval, "token-refresh-interval", 30*time.Minute, "token-refresh interval consumed by `temporal schedule apply`")
	rootCmd.PersistentFlags().BoolVar(&skipMigrations, "skip-migrations", false, "skip database migrations on startup")

	rootCmd.AddCommand(&cobra.Command{
		Use:   "serve",
		Short: "Run the MCP HTTP/stdio server (read-only; sync runs under Temporal)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return Serve(runtimeConfig())
		},
	})

	migrateCmd := &cobra.Command{
		Use:   "migrate",
		Short: "Run database migrations",
	}
	migrateCmd.AddCommand(&cobra.Command{
		Use:   "up",
		Short: "Apply schema migrations",
		RunE: func(cmd *cobra.Command, args []string) error {
			return MigrateUp(runtimeConfig())
		},
	})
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
		DatabaseURL:          databaseURL,
		MCPPort:              mcpPort,
		MetricsPort:          metricsPort,
		SyncInterval:         syncInterval,
		TokenRefreshInterval: tokenRefreshInterval,
		SkipMigrations:       skipMigrations,
	}
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
