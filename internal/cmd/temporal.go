package cmd

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/auth"
	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/kube"
	"github.com/joshdurbin/strava-mcp/internal/logging"
	"github.com/joshdurbin/strava-mcp/internal/observability"
	stravatemprol "github.com/joshdurbin/strava-mcp/internal/temporal"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/cobra"
)

var (
	temporalAddress   string
	temporalNamespace string
	temporalTaskQueue string
	authSecretName    string
	athleteID         int64
)

func temporalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "temporal",
		Short: "Temporal-based background sync (worker, schedules)",
		Long: `Runs and manages the Temporal workflows that replace the in-process
ticker workers: delta activity sync, batched zone sync, and token rotation.`,
	}

	workerCmd := &cobra.Command{
		Use:   "worker",
		Short: "Run the Temporal worker hosting Strava sync workflows and activities",
		RunE: func(cmd *cobra.Command, args []string) error {
			return TemporalWorker(runtimeConfig())
		},
	}
	addTemporalFlags(workerCmd)

	scheduleCmd := &cobra.Command{
		Use:   "schedule",
		Short: "Manage Temporal schedules for the Strava sync workflows",
	}

	applyCmd := &cobra.Command{
		Use:   "apply",
		Short: "Create or update the managed Strava sync schedules (idempotent)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return TemporalScheduleApply(runtimeConfig())
		},
	}
	addTemporalFlags(applyCmd)

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List schedules in the namespace",
		RunE: func(cmd *cobra.Command, args []string) error {
			return TemporalScheduleList()
		},
	}
	addTemporalFlags(listCmd)

	terminateCmd := &cobra.Command{
		Use:   "terminate",
		Short: "Delete managed schedules (all by default, or specific IDs)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return TemporalScheduleTerminate(args)
		},
	}
	addTemporalFlags(terminateCmd)

	scheduleCmd.AddCommand(applyCmd, listCmd, terminateCmd)
	cmd.AddCommand(workerCmd, scheduleCmd)
	return cmd
}

func addTemporalFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&temporalAddress, "temporal-address", envOrDefault("TEMPORAL_ADDRESS", "localhost:7233"), "Temporal frontend address (host:port)")
	cmd.Flags().StringVar(&temporalNamespace, "temporal-namespace", envOrDefault("TEMPORAL_NAMESPACE", "default"), "Temporal namespace")
	cmd.Flags().StringVar(&temporalTaskQueue, "task-queue", "strava-mcp", "Temporal task queue for workflows and activities")
	cmd.Flags().Int64Var(&athleteID, "athlete-id", envInt64OrDefault("STRAVA_MCP_ATHLETE_ID", 0), "Strava athlete ID this deployment syncs (required for the worker); credentials belonging to any other athlete are rejected")
	cmd.Flags().StringVar(&authSecretName, "auth-secret", envOrDefault("STRAVA_MCP_AUTH_SECRET", ""), "name of the pre-created Kubernetes auth Secret holding the Strava credentials and tokens (read and rotated through the API server); empty uses the local secrets directory (development)")
}

// buildAuthManager wires the credential store: the pre-created Kubernetes
// auth Secret in a cluster (--auth-secret), otherwise a local directory of
// one-file-per-key credentials. Rotation is serialized across worker replicas
// with a Postgres advisory lock (ADR 0013).
func buildAuthManager(sqlDB *sql.DB) (*auth.Manager, error) {
	var store auth.TokenStore
	if authSecretName != "" {
		rt, err := kube.New(kube.Config{})
		if err != nil {
			return nil, fmt.Errorf("setting up the Kubernetes client for the auth Secret: %w", err)
		}
		store = auth.NewKubeStore(rt, authSecretName)
	} else {
		store = auth.NewDirStore(secretsDir())
	}
	return auth.NewManager(store, stravatemprol.AdvisoryLocker(sqlDB)), nil
}

func temporalClientConfig() stravatemprol.ClientConfig {
	return stravatemprol.ClientConfig{
		Address:   temporalAddress,
		Namespace: temporalNamespace,
	}
}

// TemporalWorker runs a worker that polls the task queue for the sync
// workflows and their activities.
func TemporalWorker(cfg *RuntimeConfig) error {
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

	if athleteID <= 0 {
		return fmt.Errorf("--athlete-id (STRAVA_MCP_ATHLETE_ID) is required: this server syncs exactly one athlete")
	}

	authMgr, err := buildAuthManager(sqlDB)
	if err != nil {
		return err
	}
	// Fail fast, never prompt: the worker needs a complete credential set.
	if _, err := authMgr.Credentials(ctx); err != nil {
		return fmt.Errorf("authentication: %w", err)
	}
	queries := db.New(sqlDB)

	// Only the worker exports SDK metrics: they land on its /metrics endpoint.
	clientCfg := temporalClientConfig()
	clientCfg.MetricsHandler = observability.NewTemporalMetricsHandler(prometheus.DefaultRegisterer)
	tc, err := stravatemprol.Connect(clientCfg)
	if err != nil {
		return fmt.Errorf("connecting to Temporal at %s: %w", temporalAddress, err)
	}
	defer tc.Close()

	w := stravatemprol.NewWorker(stravatemprol.WorkerConfig{
		Client:    tc,
		TaskQueue: temporalTaskQueue,
		Deps: stravatemprol.ActivityDeps{
			Queries:   queries,
			Auth:      authMgr,
			AthleteID: athleteID,
		},
	})

	// Start the metrics/health server after auth + Temporal connect succeed,
	// so readiness reflects a worker that can actually take tasks (PLAN.md
	// §5.2/§5.3). Port 0 disables it (local development).
	shutdownMetrics, err := startMetricsServer(cfg.MetricsPort)
	if err != nil {
		return err
	}
	defer shutdownMetrics()

	logging.Logger.Info().
		Str("address", temporalAddress).
		Str("namespace", temporalNamespace).
		Str("task_queue", temporalTaskQueue).
		Msg("temporal worker started")

	errCh := make(chan error, 1)
	go func() { errCh <- w.Run(nil) }()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logging.Logger.Info().Msg("shutting down temporal worker")
		w.Stop()
		return <-errCh
	}
}

// TemporalScheduleApply creates or updates the managed schedules so
// their intervals track the --sync-interval / --token-refresh-interval flags.
func TemporalScheduleApply(cfg *RuntimeConfig) error {
	ctx, cancel := signalContext()
	defer cancel()

	tc, err := stravatemprol.Connect(temporalClientConfig())
	if err != nil {
		return fmt.Errorf("connecting to Temporal at %s: %w", temporalAddress, err)
	}
	defer tc.Close()

	for _, sc := range stravatemprol.ManagedSchedules(temporalTaskQueue, cfg.SyncInterval, cfg.TokenRefreshInterval) {
		created, err := stravatemprol.EnsureSchedule(ctx, tc, sc)
		if err != nil {
			return err
		}
		if created {
			logging.Logger.Info().
				Str("schedule", sc.ID).
				Str("workflow", sc.WorkflowName).
				Dur("interval", sc.Interval).
				Msg("schedule created")
		} else {
			logging.Logger.Info().
				Str("schedule", sc.ID).
				Str("workflow", sc.WorkflowName).
				Dur("interval", sc.Interval).
				Msg("schedule updated")
		}
	}
	return nil
}

// TemporalScheduleList prints the schedules in the namespace.
func TemporalScheduleList() error {
	ctx, cancel := signalContext()
	defer cancel()

	tc, err := stravatemprol.Connect(temporalClientConfig())
	if err != nil {
		return fmt.Errorf("connecting to Temporal at %s: %w", temporalAddress, err)
	}
	defer tc.Close()

	summaries, err := stravatemprol.ListSchedules(ctx, tc)
	if err != nil {
		return err
	}
	if len(summaries) == 0 {
		fmt.Println("no schedules found")
		return nil
	}
	for _, s := range summaries {
		next := "-"
		if len(s.NextActionTimes) > 0 {
			next = s.NextActionTimes[0].Format(time.RFC3339)
		}
		status := "active"
		if s.Paused {
			status = "paused"
		}
		fmt.Printf("%-28s %-24s %-8s next=%s\n", s.ID, s.WorkflowType, status, next)
		if s.Note != "" {
			fmt.Printf("%-28s note: %s\n", "", s.Note)
		}
	}
	return nil
}

// TemporalScheduleTerminate deletes schedules: the given IDs, or all managed
// schedules when no arguments are supplied.
func TemporalScheduleTerminate(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()

	tc, err := stravatemprol.Connect(temporalClientConfig())
	if err != nil {
		return fmt.Errorf("connecting to Temporal at %s: %w", temporalAddress, err)
	}
	defer tc.Close()

	ids := args
	if len(ids) == 0 {
		ids = []string{
			stravatemprol.ScheduleSyncDelta,
			stravatemprol.ScheduleZoneSync,
			stravatemprol.ScheduleTokenRefresh,
			stravatemprol.ScheduleAthleteSync,
		}
	}
	for _, id := range ids {
		if err := stravatemprol.TerminateSchedule(ctx, tc, id); err != nil {
			return err
		}
		logging.Logger.Info().Str("schedule", id).Msg("schedule terminated")
	}
	return nil
}
