package temporal

import (
	"fmt"
	"time"

	sdktemporal "go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Workflow type names as registered on the worker. Schedules reference these
// strings, so they must never change once deployed.
const (
	WorkflowSyncDelta    = "StravaSyncDelta"
	WorkflowZoneSync     = "StravaZoneSync"
	WorkflowTokenRefresh = "StravaTokenRefresh"
)

// deltaOverlapWindow is the deliberate 48h overlap on delta syncs: Strava
// activities can be recorded/uploaded late or edited after the fact, and the
// upsert keeps re-fetching the overlap window cheap and safe (PLAN.md §4.1).
const deltaOverlapWindow = 48 * time.Hour

// zoneBatchSize mirrors the legacy ZoneSyncer batch size.
const zoneBatchSize = 25

// zoneBatchPause is the small delay between zone batches ("to be nice to
// the API") from the legacy worker.
const zoneBatchPause = 500 * time.Millisecond

// defaultActivityOptions bound retries so a persistently failing activity
// (e.g. a corrupt database row) fails the workflow run instead of retrying
// forever and blocking the schedule. Quota waits are handled by workflow
// sleeps, not activity retries; permanent Strava 4xx failures are marked
// non-retryable by the activities themselves (classifyAPIError).
func defaultActivityOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout:    5 * time.Minute,
		ScheduleToCloseTimeout: 30 * time.Minute,
		RetryPolicy: &sdktemporal.RetryPolicy{
			InitialInterval:        1 * time.Second,
			BackoffCoefficient:     2.0,
			MaximumInterval:        1 * time.Minute,
			MaximumAttempts:        5,
			NonRetryableErrorTypes: []string{PremiumRequiredErrorType, ClientErrorType},
		},
	}
}

func quickActivityOptions() workflow.ActivityOptions {
	opts := defaultActivityOptions()
	opts.StartToCloseTimeout = 30 * time.Second
	opts.ScheduleToCloseTimeout = 5 * time.Minute
	opts.RetryPolicy.MaximumAttempts = 3
	return opts
}

func zoneActivityOptions() workflow.ActivityOptions {
	opts := defaultActivityOptions()
	// A batch performs up to 25 API calls; allow generous time so a slow
	// window (or a few activity-level retries) does not fail the batch.
	opts.StartToCloseTimeout = 10 * time.Minute
	opts.ScheduleToCloseTimeout = 1 * time.Hour
	return opts
}

// tokenRotationActivityOptions bounds the token rotation activity. The
// activity may block up to the §3.4 projection budget (150s) waiting for
// the kubelet to project rotated tokens, plus the Strava refresh call and
// one Secret-patch retry, so StartToClose must exceed ProjectionPollBudget.
func tokenRotationActivityOptions() workflow.ActivityOptions {
	opts := defaultActivityOptions()
	opts.StartToCloseTimeout = 4 * time.Minute
	opts.ScheduleToCloseTimeout = 10 * time.Minute
	return opts
}

// maxRotationDeferrals caps the workflow-level deferral loop (§4.3): each
// cycle re-runs the rotation activity after sleeping its Pending.Wait. The
// activity defers (success payload) when the Secret patch keeps conflicting
// or the projected file has not caught up; a persistent condition should
// fail the run so the schedule surfaces it instead of looping forever.
const maxRotationDeferrals = 10

// SyncDeltaWorkflow mirrors the legacy ActivitySyncer: delta sync from the
// watermark (latest activity start date, minus the 48h overlap), fetching
// and committing one page at a time. Because the watermark is derived from
// committed rows, it advances only as pages complete, and any crash simply
// replays from the last committed page (the upsert makes replays idempotent).
func SyncDeltaWorkflow(ctx workflow.Context) error {
	start := workflow.Now(ctx)
	err := runSyncDelta(ctx)

	status := "success"
	if err != nil {
		status = "error"
	}
	recordSyncRun(ctx, "activity", status, workflow.Now(ctx).Sub(start).Seconds())
	return err
}

func runSyncDelta(ctx workflow.Context) error {
	logger := workflow.GetLogger(ctx)
	actx := workflow.WithActivityOptions(ctx, defaultActivityOptions())

	var watermark time.Time
	if err := workflow.ExecuteActivity(actx, ActivityLoadSyncWatermark).Get(ctx, &watermark); err != nil {
		return err
	}

	afterEpoch := int64(0)
	if watermark.IsZero() {
		logger.Info("no existing activities - performing full sync")
	} else {
		afterEpoch = watermark.Add(-deltaOverlapWindow).Unix()
		logger.Info("performing delta sync",
			"watermark", watermark,
			"since", time.Unix(afterEpoch, 0).UTC())
	}

	totalSaved := 0
	for page := 1; ; page++ {
		var result FetchPageResult
		if err := workflow.ExecuteActivity(actx, ActivityFetchActivityPage, page, afterEpoch).Get(ctx, &result); err != nil {
			return err
		}

		if len(result.Activities) > 0 {
			var saved int
			if err := workflow.ExecuteActivity(actx, ActivitySaveActivities, result.Activities).Get(ctx, &saved); err != nil {
				return err
			}
			totalSaved += saved
			logger.Info("activity page saved",
				"page", page,
				"fetched", len(result.Activities),
				"saved", saved,
				"total_saved", totalSaved)
		}

		if result.Deferral != nil {
			logger.Info("rate limit deferral",
				"budget", string(result.Deferral.Budget),
				"wait_seconds", int(result.Deferral.Wait.Seconds()),
				"usage_15min", result.Deferral.Usage15Min,
				"usage_daily", result.Deferral.UsageDaily)
			if result.Deferral.Budget == BudgetDaily {
				// Daily budget: stop today's work; the next scheduled run
				// resumes after the UTC midnight reset.
				logger.Info("daily rate limit reached - stopping today's sync work")
				return nil
			}
			if err := workflow.Sleep(ctx, result.Deferral.Wait); err != nil {
				return err
			}
			// Retry the same page after the 15-minute window reset. The
			// page was either already saved (upsert-safe) or nothing was
			// fetched; re-fetching is always correct.
			continue
		}

		if len(result.Activities) == 0 {
			// Matches the legacy paging loop: an empty page ends the sync.
			logger.Info("delta sync complete", "total_saved", totalSaved)
			return nil
		}
	}
}

// ZoneSyncWorkflow mirrors the legacy ZoneSyncer.syncZonesContinuously: sync
// zones in batches, pausing across 15-minute windows, stopping the day's
// work at the daily limit, and stopping entirely once premium is known to be
// required.
func ZoneSyncWorkflow(ctx workflow.Context) error {
	start := workflow.Now(ctx)
	status, err := runZoneSync(ctx)

	if err == nil && status == "" {
		status = "success"
	}
	recordSyncRun(ctx, "zones", status, workflow.Now(ctx).Sub(start).Seconds())
	return err
}

func runZoneSync(ctx workflow.Context) (string, error) {
	logger := workflow.GetLogger(ctx)

	var remaining int64
	countCtx := workflow.WithActivityOptions(ctx, quickActivityOptions())
	if err := workflow.ExecuteActivity(countCtx, ActivityCountActivitiesWithoutZones).Get(ctx, &remaining); err != nil {
		return "error", err
	}
	if remaining == 0 {
		logger.Debug("all activities have zones synced")
		return "success", nil
	}
	logger.Info("starting zone sync", "activities_remaining", remaining)

	totalSynced := 0
	batchNum := 0
	for {
		batchNum++

		var result ZoneBatchResult
		zctx := workflow.WithActivityOptions(ctx, zoneActivityOptions())
		if err := workflow.ExecuteActivity(zctx, ActivitySyncZoneBatch, zoneBatchSize).Get(zctx, &result); err != nil {
			return "error", err
		}

		totalSynced += result.Synced

		if result.PremiumRequired {
			logger.Warn("zone sync disabled - Strava Summit subscription required",
				"info", "https://www.strava.com/summit")
			return "premium_required", nil
		}

		if result.Deferral != nil {
			logger.Info("zone sync rate limit deferral",
				"budget", string(result.Deferral.Budget),
				"wait_seconds", int(result.Deferral.Wait.Seconds()),
				"total_synced", totalSynced,
				"batches", batchNum)
			if result.Deferral.Budget == BudgetDaily {
				// Cannot wait that long: stop for this session; the next
				// scheduled run resumes after the UTC midnight reset.
				logger.Info("zone sync stopping - approaching daily rate limit")
				return "success", nil
			}
			if err := workflow.Sleep(ctx, result.Deferral.Wait); err != nil {
				return "error", err
			}
			continue
		}

		logger.Info("zone sync batch completed",
			"batch", batchNum,
			"synced", result.Synced,
			"total_synced", totalSynced,
			"remaining", remaining-int64(totalSynced))

		// Matches legacy: a short batch means we're done or hitting errors,
		// and no remaining activities means the backlog is clear.
		if result.Synced < zoneBatchSize {
			break
		}
		remaining -= int64(result.Synced)
		if remaining <= 0 {
			logger.Info("zone sync complete - all activities synced", "total_synced", totalSynced)
			break
		}

		if err := workflow.Sleep(ctx, zoneBatchPause); err != nil {
			return "error", err
		}
	}

	logger.Info("zone sync session finished", "total_synced", totalSynced, "batches", batchNum)
	return "success", nil
}

// TokenRefreshWorkflow mirrors the legacy TokenRefresher tick: refresh the
// stored tokens when the access token expires within 10 minutes, reconcile
// the projected auth Secret, and wait for the projection to catch up
// (PLAN.md §4.3). On Postgres the rotation is serialized with an advisory
// lock. Secret-patch conflicts and slow projections come back as typed
// pending results: the workflow sleeps exactly Wait and re-runs the
// idempotent activity, up to maxRotationDeferrals cycles.
func TokenRefreshWorkflow(ctx workflow.Context) error {
	logger := workflow.GetLogger(ctx)
	actx := workflow.WithActivityOptions(ctx, tokenRotationActivityOptions())

	for attempt := 1; ; attempt++ {
		var result TokenRefreshResult
		if err := workflow.ExecuteActivity(actx, ActivityRefreshTokenIfNeeded).Get(ctx, &result); err != nil {
			return err
		}

		if result.Pending == nil {
			if attempt > 1 {
				logger.Info("token rotation completed after deferrals",
					"attempts", attempt,
					"refreshed", result.Refreshed,
					"secret_patched", result.SecretPatched)
			}
			return nil
		}

		if attempt >= maxRotationDeferrals {
			return sdktemporal.NewApplicationError("TokenRotationPending",
				fmt.Sprintf("token rotation still pending after %d attempts: %s", attempt, result.Pending.Reason), false)
		}

		logger.Info("token rotation pending, deferring",
			"attempt", attempt,
			"reason", result.Pending.Reason,
			"wait_seconds", int(result.Pending.Wait.Seconds()))
		if err := workflow.Sleep(ctx, result.Pending.Wait); err != nil {
			return err
		}
	}
}

// recordSyncRun emits the legacy SyncRuns/SyncDuration/LastSuccessfulSync
// counters from an activity (workflows must stay free of side effects).
func recordSyncRun(ctx workflow.Context, kind, status string, durationSeconds float64) {
	actx := workflow.WithActivityOptions(ctx, quickActivityOptions())
	_ = workflow.ExecuteActivity(actx, ActivityRecordSyncRun, kind, status, durationSeconds).Get(ctx, nil)
}
