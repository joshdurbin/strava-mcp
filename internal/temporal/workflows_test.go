package temporal

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	sdktemporal "go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/joshdurbin/strava-mcp/internal/strava"
)

func newEnv(t *testing.T) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(SyncDeltaWorkflow)
	env.RegisterWorkflow(ZoneSyncWorkflow)
	env.RegisterWorkflow(TokenRefreshWorkflow)
	env.RegisterActivity(&Activities{})
	env.OnActivity(ActivityRecordSyncRun, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	return env
}

func TestSyncDelta_PagesUntilEmpty(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).Return(VerifyAthleteResult{}, nil)
	env.OnActivity(ActivityLoadSyncWatermark, mock.Anything).Return(time.Time{}, nil)
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 1, int64(0)).Return(SyncPageResult{Fetched: 200, Saved: 200}, nil)
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 2, int64(0)).Return(SyncPageResult{Fetched: 3, Saved: 3}, nil)
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 3, int64(0)).Return(SyncPageResult{}, nil)

	env.ExecuteWorkflow(SyncDeltaWorkflow, SyncDeltaInput{})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
}

// A 15-minute deferral must sleep and then retry the same page; a deferral
// that arrives with data must advance instead of re-fetching.
func TestSyncDelta_RateLimitDeferral(t *testing.T) {
	env := newEnv(t)
	wait := 7 * time.Minute
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).Return(VerifyAthleteResult{}, nil)
	env.OnActivity(ActivityLoadSyncWatermark, mock.Anything).Return(time.Time{}, nil)

	defer1 := &RateLimitDeferral{Budget: BudgetFifteenMin, Wait: wait}
	// Page 1: deferred before any request, then succeeds after the sleep.
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 1, int64(0)).Return(SyncPageResult{Deferral: defer1}, nil).Once()
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 1, int64(0)).Return(SyncPageResult{Fetched: 5, Saved: 5, Deferral: defer1}, nil).Once()
	// Page 2 follows the data-carrying deferral without re-fetching page 1.
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 2, int64(0)).Return(SyncPageResult{}, nil).Once()

	start := env.Now()
	env.ExecuteWorkflow(SyncDeltaWorkflow, SyncDeltaInput{})
	require.NoError(t, env.GetWorkflowError())
	require.GreaterOrEqual(t, env.Now().Sub(start), 2*wait, "workflow must sleep out both deferrals")
	env.AssertExpectations(t)
}

func TestSyncDelta_DailyDeferralStopsRun(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).Return(VerifyAthleteResult{}, nil)
	env.OnActivity(ActivityLoadSyncWatermark, mock.Anything).Return(time.Time{}, nil)
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 1, int64(0)).
		Return(SyncPageResult{Deferral: &RateLimitDeferral{Budget: BudgetDaily, Wait: 5 * time.Hour}}, nil).Once()

	env.ExecuteWorkflow(SyncDeltaWorkflow, SyncDeltaInput{})
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivitySyncActivityPage, 1)
}

func TestSyncDelta_ContinuesAsNew(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).Return(VerifyAthleteResult{}, nil)
	env.OnActivity(ActivityLoadSyncWatermark, mock.Anything).Return(time.Time{}, nil)
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, mock.Anything, int64(0)).Return(SyncPageResult{Fetched: 200, Saved: 200}, nil)

	env.ExecuteWorkflow(SyncDeltaWorkflow, SyncDeltaInput{})
	err := env.GetWorkflowError()
	require.Error(t, err)
	require.Contains(t, err.Error(), "continue as new")
	env.AssertNumberOfCalls(t, ActivitySyncActivityPage, maxPagesPerRun)
}

func TestSyncDelta_AthleteMismatchFailsFast(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).
		Return(VerifyAthleteResult{}, sdktemporal.NewNonRetryableApplicationError("wrong athlete", AthleteMismatchErrorType, nil))

	env.ExecuteWorkflow(SyncDeltaWorkflow, SyncDeltaInput{})
	require.Error(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityVerifyAthlete, 1) // not retried
	env.AssertNotCalled(t, ActivitySyncActivityPage, mock.Anything, mock.Anything, mock.Anything)
}

func TestSyncDelta_PermanentErrorsAreNotRetried(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).Return(VerifyAthleteResult{}, nil)
	env.OnActivity(ActivityLoadSyncWatermark, mock.Anything).Return(time.Time{}, nil)
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 1, int64(0)).
		Return(SyncPageResult{}, classifyAPIError(&strava.StatusError{StatusCode: 401}))

	env.ExecuteWorkflow(SyncDeltaWorkflow, SyncDeltaInput{})
	require.Error(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivitySyncActivityPage, 1)
}

func TestSyncDelta_TransientErrorsRetry(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).Return(VerifyAthleteResult{}, nil)
	env.OnActivity(ActivityLoadSyncWatermark, mock.Anything).Return(time.Time{}, nil)
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 1, int64(0)).Return(SyncPageResult{}, errors.New("connection reset")).Twice()
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 1, int64(0)).Return(SyncPageResult{}, nil).Once()

	env.ExecuteWorkflow(SyncDeltaWorkflow, SyncDeltaInput{})
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivitySyncActivityPage, 3)
}

func TestTokenRefresh_Succeeds(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityRefreshTokenIfNeeded, mock.Anything).Return(TokenRefreshResult{Refreshed: true}, nil)

	env.ExecuteWorkflow(TokenRefreshWorkflow)
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityRefreshTokenIfNeeded, 1)
}

// A rejected refresh token is permanent until the user re-bootstraps: the
// activity is attempted once and the run fails visibly.
func TestTokenRefresh_RejectedRefreshTokenIsNotRetried(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityRefreshTokenIfNeeded, mock.Anything).
		Return(TokenRefreshResult{}, sdktemporal.NewNonRetryableApplicationError("rejected", ClientErrorType, nil))

	env.ExecuteWorkflow(TokenRefreshWorkflow)
	require.Error(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityRefreshTokenIfNeeded, 1)
}

// Transient failures (Secret API blip, network) retry under the policy.
func TestTokenRefresh_TransientErrorRetries(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityRefreshTokenIfNeeded, mock.Anything).Return(TokenRefreshResult{}, errors.New("connection reset")).Once()
	env.OnActivity(ActivityRefreshTokenIfNeeded, mock.Anything).Return(TokenRefreshResult{Refreshed: true}, nil).Once()

	env.ExecuteWorkflow(TokenRefreshWorkflow)
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityRefreshTokenIfNeeded, 2)
}

func TestZoneSync_PremiumStopsEarly(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).Return(VerifyAthleteResult{}, nil)
	env.OnActivity(ActivityCountActivitiesWithoutZones, mock.Anything).Return(int64(100), nil)
	env.OnActivity(ActivitySyncZoneBatch, mock.Anything, zoneBatchSize).Return(ZoneBatchResult{PremiumRequired: true}, nil).Once()

	env.ExecuteWorkflow(ZoneSyncWorkflow)
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivitySyncZoneBatch, 1)
}

func TestAthleteSync_DeferralEndsRunWithoutSleeping(t *testing.T) {
	env := newEnv(t)
	env.RegisterWorkflow(AthleteSyncWorkflow)
	env.OnActivity(ActivitySyncAthleteSnapshot, mock.Anything).
		Return(AthleteSnapshotResult{Deferral: &RateLimitDeferral{Budget: BudgetFifteenMin, Wait: 10 * time.Minute}}, nil)

	start := env.Now()
	env.ExecuteWorkflow(AthleteSyncWorkflow)
	require.NoError(t, env.GetWorkflowError())
	require.Less(t, env.Now().Sub(start), time.Minute)
}

// Quota pressure while verifying the athlete is a typed deferral: a 15-minute
// one sleeps and retries, a daily one ends the run without error or syncing.
func TestSyncDelta_VerifyDeferralSleepsThenProceeds(t *testing.T) {
	env := newEnv(t)
	wait := 9 * time.Minute
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).
		Return(VerifyAthleteResult{Deferral: &RateLimitDeferral{Budget: BudgetFifteenMin, Wait: wait}}, nil).Once()
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).Return(VerifyAthleteResult{}, nil).Once()
	env.OnActivity(ActivityLoadSyncWatermark, mock.Anything).Return(time.Time{}, nil)
	env.OnActivity(ActivitySyncActivityPage, mock.Anything, 1, int64(0)).Return(SyncPageResult{}, nil)

	start := env.Now()
	env.ExecuteWorkflow(SyncDeltaWorkflow, SyncDeltaInput{})
	require.NoError(t, env.GetWorkflowError())
	require.GreaterOrEqual(t, env.Now().Sub(start), wait)
	env.AssertNumberOfCalls(t, ActivityVerifyAthlete, 2)
}

func TestSyncDelta_VerifyDailyDeferralStopsQuietly(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).
		Return(VerifyAthleteResult{Deferral: &RateLimitDeferral{Budget: BudgetDaily, Wait: time.Hour}}, nil)

	env.ExecuteWorkflow(SyncDeltaWorkflow, SyncDeltaInput{})
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityVerifyAthlete, 1)
	env.AssertNotCalled(t, ActivitySyncActivityPage, mock.Anything, mock.Anything, mock.Anything)
}

func TestZoneSync_VerifyDailyDeferralStopsQuietly(t *testing.T) {
	env := newEnv(t)
	env.OnActivity(ActivityVerifyAthlete, mock.Anything).
		Return(VerifyAthleteResult{Deferral: &RateLimitDeferral{Budget: BudgetDaily, Wait: time.Hour}}, nil)

	env.ExecuteWorkflow(ZoneSyncWorkflow)
	require.NoError(t, env.GetWorkflowError())
	env.AssertNotCalled(t, ActivityCountActivitiesWithoutZones, mock.Anything)
}
