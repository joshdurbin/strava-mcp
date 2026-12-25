package temporal

import (
	"context"
	"errors"
	"fmt"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	sdkclient "go.temporal.io/sdk/client"
)

// Schedule IDs. Fixed strings so repeated `temporal schedule apply` runs
// update in place instead of piling up duplicates (replacing the old
// Kubernetes CronJob names, PLAN.md §4.1).
const (
	ScheduleSyncDelta    = "strava-mcp-sync-delta"
	ScheduleZoneSync     = "strava-mcp-zone-sync"
	ScheduleTokenRefresh = "strava-mcp-token-refresh"
	ScheduleAthleteSync  = "strava-mcp-athlete-sync"
)

// athleteSyncInterval: profile/totals change slowly and cost two requests.
const athleteSyncInterval = 6 * time.Hour

// ScheduleConfig describes one managed schedule: which workflow to run, how
// often, and on which task queue.
type ScheduleConfig struct {
	ID           string
	WorkflowName string
	Interval     time.Duration
	TaskQueue    string
	// Args are the workflow arguments. Workflows with an input struct get an
	// explicit zero value so decoding never depends on SDK tolerance for
	// missing arguments.
	Args []any
}

// ManagedSchedules returns the three schedules the Strava sync needs,
// mirroring the legacy ticker intervals (delta + zones on the sync interval,
// token refresh on its own interval).
func ManagedSchedules(taskQueue string, syncInterval, tokenRefreshInterval time.Duration) []ScheduleConfig {
	return []ScheduleConfig{
		{ID: ScheduleSyncDelta, WorkflowName: WorkflowSyncDelta, Interval: syncInterval, TaskQueue: taskQueue, Args: []any{SyncDeltaInput{}}},
		{ID: ScheduleZoneSync, WorkflowName: WorkflowZoneSync, Interval: syncInterval, TaskQueue: taskQueue},
		{ID: ScheduleAthleteSync, WorkflowName: WorkflowAthleteSync, Interval: athleteSyncInterval, TaskQueue: taskQueue},
		{ID: ScheduleTokenRefresh, WorkflowName: WorkflowTokenRefresh, Interval: tokenRefreshInterval, TaskQueue: taskQueue},
	}
}

// EnsureSchedule creates the schedule if it does not exist, or updates its
// spec/action when it does (idempotent; safe to run on every deploy). It
// reports whether the schedule was created.
func EnsureSchedule(ctx context.Context, c sdkclient.Client, cfg ScheduleConfig) (bool, error) {
	if cfg.ID == "" || cfg.Interval <= 0 {
		return false, fmt.Errorf("schedule %q requires an ID and a positive interval", cfg.ID)
	}

	schedules := c.ScheduleClient()
	handle := schedules.GetHandle(ctx, cfg.ID)

	spec := sdkclient.ScheduleSpec{
		Intervals: []sdkclient.ScheduleIntervalSpec{{Every: cfg.Interval}},
	}
	action := &sdkclient.ScheduleWorkflowAction{
		Workflow:  cfg.WorkflowName,
		TaskQueue: cfg.TaskQueue,
		Args:      cfg.Args,
	}

	if _, err := handle.Describe(ctx); err == nil {
		// Exists: refresh spec and action so interval/queue changes propagate.
		if err := handle.Update(ctx, sdkclient.ScheduleUpdateOptions{
			DoUpdate: func(sdkclient.ScheduleUpdateInput) (*sdkclient.ScheduleUpdate, error) {
				return &sdkclient.ScheduleUpdate{
					Schedule: &sdkclient.Schedule{
						Spec:   &spec,
						Action: action,
						Policy: &sdkclient.SchedulePolicies{
							Overlap:        enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
							CatchupWindow:  0, // server default (one year)
							PauseOnFailure: false,
						},
					},
				}, nil
			},
		}); err != nil {
			return false, fmt.Errorf("updating schedule %s: %w", cfg.ID, err)
		}
		return false, nil
	} else {
		var notFound *serviceerror.NotFound
		if !errors.As(err, &notFound) {
			return false, fmt.Errorf("checking schedule %s: %w", cfg.ID, err)
		}
	}

	if _, err := schedules.Create(ctx, sdkclient.ScheduleOptions{
		ID:      cfg.ID,
		Spec:    spec,
		Action:  action,
		Overlap: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP,
	}); err != nil {
		return false, fmt.Errorf("creating schedule %s: %w", cfg.ID, err)
	}
	return true, nil
}

// ScheduleSummary is a compact view of a schedule for CLI output.
type ScheduleSummary struct {
	ID              string
	WorkflowType    string
	Paused          bool
	Note            string
	NextActionTimes []time.Time
}

// ListSchedules returns a summary of every schedule in the namespace.
func ListSchedules(ctx context.Context, c sdkclient.Client) ([]ScheduleSummary, error) {
	iterator, err := c.ScheduleClient().List(ctx, sdkclient.ScheduleListOptions{PageSize: 100})
	if err != nil {
		return nil, fmt.Errorf("listing schedules: %w", err)
	}

	var summaries []ScheduleSummary
	for iterator.HasNext() {
		entry, err := iterator.Next()
		if err != nil {
			return nil, fmt.Errorf("reading schedules: %w", err)
		}
		summary := ScheduleSummary{
			ID:              entry.ID,
			WorkflowType:    entry.WorkflowType.Name,
			Paused:          entry.Paused,
			Note:            entry.Note,
			NextActionTimes: entry.NextActionTimes,
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

// TerminateSchedule deletes a schedule entirely.
func TerminateSchedule(ctx context.Context, c sdkclient.Client, id string) error {
	if err := c.ScheduleClient().GetHandle(ctx, id).Delete(ctx); err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return nil
		}
		return fmt.Errorf("deleting schedule %s: %w", id, err)
	}
	return nil
}
