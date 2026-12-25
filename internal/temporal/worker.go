package temporal

import (
	sdkclient "go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"
	sdkworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// WorkerConfig configures a Temporal worker hosting the Strava sync
// workflows and activities.
type WorkerConfig struct {
	Client    sdkclient.Client
	TaskQueue string
	Logger    sdklog.Logger
	Deps      ActivityDeps
}

// NewWorker builds a worker with all Strava workflows and activities
// registered. Workflow names are explicit constants (schedules reference
// them); activity names are the exported method names on Activities.
func NewWorker(cfg WorkerConfig) sdkworker.Worker {
	w := sdkworker.New(cfg.Client, cfg.TaskQueue, sdkworker.Options{
		Identity: "strava-mcp-worker",
	})

	w.RegisterWorkflowWithOptions(SyncDeltaWorkflow, workflow.RegisterOptions{Name: WorkflowSyncDelta})
	w.RegisterWorkflowWithOptions(ZoneSyncWorkflow, workflow.RegisterOptions{Name: WorkflowZoneSync})
	w.RegisterWorkflowWithOptions(AthleteSyncWorkflow, workflow.RegisterOptions{Name: WorkflowAthleteSync})
	w.RegisterWorkflowWithOptions(TokenRefreshWorkflow, workflow.RegisterOptions{Name: WorkflowTokenRefresh})

	w.RegisterActivity(NewActivities(cfg.Deps))
	return w
}
