package temporal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	sdkactivity "go.temporal.io/sdk/activity"
	sdktemporal "go.temporal.io/sdk/temporal"
	"golang.org/x/oauth2"

	"github.com/joshdurbin/strava-mcp/internal/auth"
	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/logging"
	"github.com/joshdurbin/strava-mcp/internal/observability"
	"github.com/joshdurbin/strava-mcp/internal/strava"
	syncsvc "github.com/joshdurbin/strava-mcp/internal/sync"
)

// Activity names referenced from workflows. They match the exported method
// names registered by worker.RegisterActivity.
const (
	ActivityLoadSyncWatermark           = "LoadSyncWatermark"
	ActivitySyncActivityPage            = "SyncActivityPage"
	ActivityVerifyAthlete               = "VerifyAthlete"
	ActivitySyncAthleteSnapshot         = "SyncAthleteSnapshot"
	ActivityCountActivitiesWithoutZones = "CountActivitiesWithoutZones"
	ActivitySyncZoneBatch               = "SyncZoneBatch"
	ActivityRefreshTokenIfNeeded        = "RefreshTokenIfNeeded"
	ActivityRecordSyncRun               = "RecordSyncRun"
)

// PremiumRequiredErrorType is the Temporal error type for permanent
// Strava Summit failures. Activities report premium via result flags today,
// but any future *ApplicationError carrying this type is registered as
// non-retryable in the activity RetryPolicies.
const PremiumRequiredErrorType = "StravaPremiumRequired"

// ClientErrorType is the Temporal error type for permanent Strava API
// failures (4xx responses other than 429/402, which the quota machinery
// handles). Activities wrap them as non-retryable so Temporal fails the run
// fast instead of burning attempts on a permanent error (ADR 0003).
const ClientErrorType = "StravaClientError"

// AthleteMismatchErrorType is the non-retryable error type raised when the
// credentials belong to a different athlete than the configured one. Retrying
// can never fix it, and syncing would pollute the single-athlete database.
const AthleteMismatchErrorType = "StravaAthleteMismatch"

// tokenRefreshWindow mirrors the legacy TokenRefresher: refresh when the
// access token expires within this window.
const tokenRefreshWindow = 10 * time.Minute

// tokenAdvisoryLockKey is the Postgres session advisory lock key used to
// serialize token rotation across worker replicas (ADR 0013).
const tokenAdvisoryLockKey int64 = 0x537472617661 // "Strava"

// ActivityDeps bundles everything the activity implementations need.
type ActivityDeps struct {
	// Queries runs the sqlc-generated database queries.
	Queries *db.Queries

	// Auth hands out access tokens and rotates them. Credentials live in the
	// Kubernetes auth Secret (or a local directory), never in Postgres.
	Auth *auth.Manager

	// AthleteID is the one Strava athlete this deployment syncs. Required:
	// the worker refuses to sync credentials belonging to anyone else.
	AthleteID int64
}

// SyncPageResult is the success payload of SyncActivityPage. Only counts
// cross the activity boundary (never activity bodies), keeping workflow
// history small. Quota exhaustion is reported through Deferral (a typed
// deferred result), not an error, so the workflow can sleep exactly until
// the budget window resets and retry the same page (ADR 0003).
type SyncPageResult struct {
	Fetched  int
	Saved    int
	Deferral *RateLimitDeferral
}

// ZoneBatchResult is the success payload of SyncZoneBatch.
type ZoneBatchResult struct {
	Synced          int
	Deferral        *RateLimitDeferral
	PremiumRequired bool
}

// Activities holds the implementations of every Temporal activity. A single
// instance is registered with the worker; it keeps one Strava client (and
// the last rate limit snapshot) so quota state accumulates across calls the
// same way the legacy in-process workers accumulated it per sync session.
type Activities struct {
	deps ActivityDeps

	mu                  sync.Mutex
	stravaClient        *strava.Client
	clientToken         string
	lastRateLimit       strava.RateLimitInfo
	lastRateLimitAt     time.Time
	zonePremiumRequired bool
	verifiedToken       string
}

// NewActivities creates the activity implementation for worker registration.
func NewActivities(deps ActivityDeps) *Activities {
	return &Activities{deps: deps}
}

// LoadSyncWatermark returns the start date of the most recent activity, or
// the zero time when the database is empty (which triggers a full sync).
func (a *Activities) LoadSyncWatermark(ctx context.Context) (time.Time, error) {
	activities, err := a.deps.Queries.GetRecentActivities(ctx, 1)
	if err != nil {
		return time.Time{}, fmt.Errorf("loading sync watermark: %w", err)
	}
	if len(activities) == 0 || !activities[0].StartDate.Valid {
		return time.Time{}, nil
	}
	return activities[0].StartDate.Time, nil
}

// VerifyAthlete confirms the stored credentials belong to the configured
// athlete. The result is cached per access token so the extra API request is
// paid once per token rotation, not once per workflow run. A mismatch is a
// non-retryable error: it is permanent configuration drift, not a transient
// failure. Quota pressure is a typed Deferral result, never an error (ADR
// 0003), so the workflow decides whether to sleep or stop for the day.
func (a *Activities) VerifyAthlete(ctx context.Context) (VerifyAthleteResult, error) {
	if a.deps.AthleteID <= 0 {
		return VerifyAthleteResult{}, sdktemporal.NewNonRetryableApplicationError("athlete id is not configured", AthleteMismatchErrorType, nil)
	}

	client, err := a.client(ctx)
	if err != nil {
		return VerifyAthleteResult{}, fmt.Errorf("obtaining access token: %w", err)
	}

	a.mu.Lock()
	verified := a.verifiedToken == a.clientToken && a.verifiedToken != ""
	a.mu.Unlock()
	if verified {
		return VerifyAthleteResult{}, nil
	}

	if deferral := a.proactiveDeferral(); deferral != nil {
		return VerifyAthleteResult{Deferral: deferral}, nil
	}

	athlete, rateLimit, err := client.FetchAthlete(ctx)
	a.recordRateLimit(rateLimit)
	if errors.Is(err, strava.ErrRateLimited) {
		return VerifyAthleteResult{Deferral: a.rateLimitDeferral(rateLimit)}, nil
	}
	if err != nil {
		return VerifyAthleteResult{}, classifyAPIError(fmt.Errorf("fetching athlete: %w", err))
	}
	if athlete.ID != a.deps.AthleteID {
		return VerifyAthleteResult{}, sdktemporal.NewNonRetryableApplicationError(
			fmt.Sprintf("credentials belong to athlete %d, configured athlete is %d", athlete.ID, a.deps.AthleteID),
			AthleteMismatchErrorType, nil)
	}

	a.mu.Lock()
	a.verifiedToken = a.clientToken
	a.mu.Unlock()
	return VerifyAthleteResult{}, nil
}

// VerifyAthleteResult carries a quota deferral instead of an error; a nil
// Deferral means the credentials were verified (or already cached).
type VerifyAthleteResult struct {
	Deferral *RateLimitDeferral
}

// rateLimitBufferCopy mirrors the strava package's internal buffer so the
// activity can distinguish "daily budget truly exhausted" from "approaching".
const rateLimitBufferCopy = 5

// AthleteSnapshotResult reports whether the snapshot was refreshed. Deferred
// means the quota budget was tight; the next schedule tick simply tries again
// (the snapshot is a low-priority, slowly-changing resource).
type AthleteSnapshotResult struct {
	Synced   bool
	Deferral *RateLimitDeferral
}

// SyncAthleteSnapshot stores the athlete's profile and Strava-computed totals
// for the MCP server's athlete tools. It costs three API requests
// and doubles as athlete verification: the profile ID must match the
// configured athlete before anything is written.
func (a *Activities) SyncAthleteSnapshot(ctx context.Context) (AthleteSnapshotResult, error) {
	if a.deps.AthleteID <= 0 {
		return AthleteSnapshotResult{}, sdktemporal.NewNonRetryableApplicationError("athlete id is not configured", AthleteMismatchErrorType, nil)
	}
	if deferral := a.proactiveDeferral(); deferral != nil {
		return AthleteSnapshotResult{Deferral: deferral}, nil
	}

	client, err := a.client(ctx)
	if err != nil {
		return AthleteSnapshotResult{}, fmt.Errorf("obtaining access token: %w", err)
	}

	athlete, rateLimit, err := client.FetchAthlete(ctx)
	a.recordRateLimit(rateLimit)
	if errors.Is(err, strava.ErrRateLimited) {
		return AthleteSnapshotResult{Deferral: a.rateLimitDeferral(rateLimit)}, nil
	}
	if err != nil {
		return AthleteSnapshotResult{}, classifyAPIError(fmt.Errorf("fetching athlete: %w", err))
	}
	if athlete.ID != a.deps.AthleteID {
		return AthleteSnapshotResult{}, sdktemporal.NewNonRetryableApplicationError(
			fmt.Sprintf("credentials belong to athlete %d, configured athlete is %d", athlete.ID, a.deps.AthleteID),
			AthleteMismatchErrorType, nil)
	}

	stats, rateLimit, err := client.FetchAthleteStats(ctx, athlete.ID)
	a.recordRateLimit(rateLimit)
	if errors.Is(err, strava.ErrRateLimited) {
		return AthleteSnapshotResult{Deferral: a.rateLimitDeferral(rateLimit)}, nil
	}
	if err != nil {
		return AthleteSnapshotResult{}, classifyAPIError(fmt.Errorf("fetching athlete stats: %w", err))
	}

	// Zone settings are optional: they need profile:read_all, so a 401/403
	// stores "not available" ({}) instead of failing the whole snapshot.
	zonesJSON := json.RawMessage("{}")
	zones, rateLimit, err := client.FetchAthleteZones(ctx)
	a.recordRateLimit(rateLimit)
	var statusErr *strava.StatusError
	switch {
	case errors.Is(err, strava.ErrRateLimited):
		return AthleteSnapshotResult{Deferral: a.rateLimitDeferral(rateLimit)}, nil
	case errors.As(err, &statusErr) && (statusErr.StatusCode == 401 || statusErr.StatusCode == 403):
		logging.Logger.Warn().Int("status", statusErr.StatusCode).Msg("athlete zones not available; token may lack profile:read_all")
	case err != nil:
		return AthleteSnapshotResult{}, classifyAPIError(fmt.Errorf("fetching athlete zones: %w", err))
	default:
		if zonesJSON, err = json.Marshal(zones); err != nil {
			return AthleteSnapshotResult{}, fmt.Errorf("encoding athlete zones: %w", err)
		}
	}

	profileJSON, err := json.Marshal(athlete)
	if err != nil {
		return AthleteSnapshotResult{}, fmt.Errorf("encoding athlete profile: %w", err)
	}
	statsJSON, err := json.Marshal(stats)
	if err != nil {
		return AthleteSnapshotResult{}, fmt.Errorf("encoding athlete stats: %w", err)
	}
	if err := a.deps.Queries.UpsertAthleteSnapshot(ctx, db.UpsertAthleteSnapshotParams{
		AthleteID: athlete.ID,
		Profile:   profileJSON,
		Stats:     statsJSON,
		Zones:     zonesJSON,
	}); err != nil {
		return AthleteSnapshotResult{}, fmt.Errorf("saving athlete snapshot: %w", err)
	}
	return AthleteSnapshotResult{Synced: true}, nil
}

// SyncActivityPage fetches one page (200 activities) of the athlete's
// activity list and upserts it, page being 1-based and afterEpoch filtering
// activities starting after that Unix epoch (0 = no time filter). Fetch and
// save share one activity so only counts travel through workflow history.
// Replays are safe because the upsert is idempotent (ADR 0003).
//
// Before hitting the API it consults the last rate limit snapshot so we do
// not burn requests into an exhausted window; after fetching it returns a
// typed deferral when the response headers show we are approaching either
// budget (the fetched page is still saved).
func (a *Activities) SyncActivityPage(ctx context.Context, page int, afterEpoch int64) (SyncPageResult, error) {
	sdkactivity.RecordHeartbeat(ctx, 0)
	if deferral := a.proactiveDeferral(); deferral != nil {
		logging.Logger.Info().Str("deferral", deferral.String()).
			Int("page", page).
			Msg("activity fetch deferred before request - rate limit budget exhausted")
		return SyncPageResult{Deferral: deferral}, nil
	}

	client, err := a.client(ctx)
	if err != nil {
		return SyncPageResult{}, fmt.Errorf("obtaining access token: %w", err)
	}

	activities, rateLimit, err := client.FetchActivitiesPage(ctx, page, afterEpoch)
	a.recordRateLimit(rateLimit)
	if err != nil {
		if errors.Is(err, strava.ErrRateLimited) {
			// 429 from the API: defer to the workflow instead of failing.
			deferral := a.rateLimitDeferral(rateLimit)
			logging.Logger.Info().Str("deferral", deferral.String()).
				Int("page", page).
				Msg("activity fetch rate limited, deferring")
			return SyncPageResult{Deferral: deferral}, nil
		}
		return SyncPageResult{}, classifyAPIError(fmt.Errorf("fetching activity page %d: %w", page, err))
	}
	observability.ActivitiesFetched.Add(float64(len(activities)))

	result := SyncPageResult{Fetched: len(activities)}
	for _, activity := range activities {
		if activity.Athlete.ID != 0 && activity.Athlete.ID != a.deps.AthleteID {
			return result, sdktemporal.NewNonRetryableApplicationError(
				fmt.Sprintf("activity %d belongs to athlete %d, configured athlete is %d",
					activity.ID, activity.Athlete.ID, a.deps.AthleteID),
				AthleteMismatchErrorType, nil)
		}
		if err := a.deps.Queries.CreateActivity(ctx, syncsvc.ConvertActivityToParams(activity)); err != nil {
			return result, fmt.Errorf("saving activity %d (%s): %w", activity.ID, activity.Name, err)
		}
		result.Saved++
		sdkactivity.RecordHeartbeat(ctx, result.Saved)
	}
	observability.ActivitiesSaved.Add(float64(result.Saved))

	if deferral := DeferForRateLimit(rateLimit); deferral != nil {
		result.Deferral = deferral
	}
	return result, nil
}

// CountActivitiesWithoutZones reports how many activities still need zone sync.
func (a *Activities) CountActivitiesWithoutZones(ctx context.Context) (int64, error) {
	count, err := a.deps.Queries.CountActivitiesWithoutZones(ctx)
	if err != nil {
		return 0, fmt.Errorf("counting activities without zones: %w", err)
	}
	return count, nil
}

// SyncZoneBatch syncs zones for up to batchSize activities that do not have
// zone data yet, mirroring the legacy ZoneSyncer batch semantics: premium
// required and rate limit exhaustion are reported as result fields (typed
// deferred results per ADR 0003), everything else is an error for
// Temporal to retry.
func (a *Activities) SyncZoneBatch(ctx context.Context, batchSize int) (ZoneBatchResult, error) {
	a.mu.Lock()
	premium := a.zonePremiumRequired
	a.mu.Unlock()
	if premium {
		return ZoneBatchResult{PremiumRequired: true}, nil
	}

	if deferral := a.proactiveDeferral(); deferral != nil {
		logging.Logger.Info().Str("deferral", deferral.String()).
			Msg("zone batch deferred before request - rate limit budget exhausted")
		return ZoneBatchResult{Deferral: deferral}, nil
	}

	client, err := a.client(ctx)
	if err != nil {
		return ZoneBatchResult{}, fmt.Errorf("obtaining access token: %w", err)
	}

	service := syncsvc.NewService(a.deps.Queries, client)
	// Heartbeat per activity so a hung batch is detected by HeartbeatTimeout
	// instead of waiting out StartToCloseTimeout.
	synced, err := service.SyncZones(ctx, batchSize, func(current, _ int, _ int64) {
		sdkactivity.RecordHeartbeat(ctx, current)
	})

	rateLimit := client.GetRateLimit()
	a.recordRateLimit(rateLimit)

	switch {
	case errors.Is(err, syncsvc.ErrPremiumRequired):
		a.mu.Lock()
		a.zonePremiumRequired = true
		a.mu.Unlock()
		logging.Logger.Warn().
			Str("info", "https://www.strava.com/summit").
			Msg("zone sync disabled - Activity Zones API requires Strava Summit (premium) subscription")
		return ZoneBatchResult{Synced: synced, PremiumRequired: true}, nil
	case errors.Is(err, syncsvc.ErrRateLimited):
		deferral := a.rateLimitDeferral(rateLimit)
		logging.Logger.Info().Str("deferral", deferral.String()).
			Int("total_synced", synced).
			Msg("zone batch hit rate limit, deferring")
		return ZoneBatchResult{Synced: synced, Deferral: deferral}, nil
	case err != nil:
		observability.ZoneBatches.WithLabelValues("error").Inc()
		return ZoneBatchResult{}, classifyAPIError(err)
	}
	observability.ZoneBatches.WithLabelValues("success").Inc()

	result := ZoneBatchResult{Synced: synced}
	if deferral := DeferForRateLimit(rateLimit); deferral != nil {
		result.Deferral = deferral
	}
	return result, nil
}

// rateLimitDeferral decides which budget blocks further work after an actual
// rate limit signal: daily means stop for the UTC day, otherwise wait for
// the 15-minute window.
func (a *Activities) rateLimitDeferral(info strava.RateLimitInfo) *RateLimitDeferral {
	if info.IsApproachingDailyLimit() && info.UsageDaily >= info.LimitDaily-rateLimitBufferCopy {
		return newDeferral(BudgetDaily, info.TimeUntilDailyReset, info)
	}
	return FifteenMinDeferral(info)
}

// classifyAPIError maps Strava API failures onto Temporal retry semantics
// (ADR 0003: Temporal owns retries). 4xx responses other than 429/402 -
// which never reach here because the quota machinery handles them - are
// permanent for this credential set, so they become non-retryable
// ApplicationErrors and fail the workflow run fast. 5xx and network errors
// stay retryable under the activity retry policy.
func classifyAPIError(err error) error {
	var statusErr *strava.StatusError
	if errors.As(err, &statusErr) && statusErr.StatusCode >= 400 && statusErr.StatusCode < 500 {
		return sdktemporal.NewNonRetryableApplicationError(err.Error(), ClientErrorType, err)
	}
	return err
}

// RefreshTokenIfNeeded refreshes the Strava tokens when the access token
// expires within the refresh window and writes the rotated set back to the
// auth Secret (ADR 0013). A Postgres advisory lock (taken by the Manager's
// Locker) keeps one rotator across worker replicas: Strava invalidates a
// consumed refresh token, so two concurrent refreshes would break the pair.
func (a *Activities) RefreshTokenIfNeeded(ctx context.Context) (TokenRefreshResult, error) {
	refreshed, acquired, err := a.deps.Auth.RefreshIfNeeded(ctx, tokenRefreshWindow)
	if err != nil {
		observability.TokenRefreshes.WithLabelValues("error").Inc()
		if errors.Is(err, auth.ErrSaveFailed) {
			// Strava accepted the refresh but the new set was not stored: the
			// old refresh token may be consumed. Surface loudly.
			observability.SecretRotations.WithLabelValues("error").Inc()
			logging.Logger.Error().Err(err).Msg("refreshed tokens could not be saved; re-run `auth bootstrap` if the next refresh is rejected")
			return TokenRefreshResult{}, err
		}
		var retrieveErr *oauth2.RetrieveError
		if errors.As(err, &retrieveErr) && retrieveErr.Response != nil &&
			isRefreshRejection(retrieveErr.Response.StatusCode) {
			// Strava rejected the refresh token: permanent until re-bootstrap.
			// Other statuses (429, 5xx) are transient and retry.
			return TokenRefreshResult{}, sdktemporal.NewNonRetryableApplicationError(
				"strava rejected the refresh token; run `strava-mcp auth bootstrap`", ClientErrorType, err)
		}
		return TokenRefreshResult{}, err
	}
	if !acquired {
		logging.Logger.Info().Msg("token refresh skipped - another worker holds the rotation lock")
		return TokenRefreshResult{}, nil
	}
	if refreshed {
		observability.TokenRefreshes.WithLabelValues("success").Inc()
		observability.SecretRotations.WithLabelValues("patched").Inc()
		logging.Logger.Info().Msg("token refreshed and stored")
	}
	return TokenRefreshResult{Refreshed: refreshed}, nil
}

// isRefreshRejection reports whether a token-endpoint status means the
// credentials themselves were refused (400 invalid_grant, 401, 403).
func isRefreshRejection(status int) bool {
	return status == 400 || status == 401 || status == 403
}

// TokenRefreshResult is the success payload of RefreshTokenIfNeeded.
type TokenRefreshResult struct {
	// Refreshed reports whether new tokens were obtained from Strava this run
	// (false when the stored token was still fresh or another worker rotated).
	Refreshed bool
}

// AdvisoryLocker returns an auth.Locker backed by a Postgres session advisory
// lock on a pinned connection: the single-rotator guarantee across replicas.
func AdvisoryLocker(sqlDB *sql.DB) auth.Locker {
	return func(ctx context.Context, fn func() error) (bool, error) {
		return withAdvisoryLock(ctx, sqlDB, tokenAdvisoryLockKey, fn)
	}
}

// RecordSyncRun keeps parity with the legacy observability counters
// (SyncRuns / SyncDuration / LastSuccessfulSync). Workflows delegate here
// because workflow code must stay deterministic and free of side effects.
func (a *Activities) RecordSyncRun(_ context.Context, kind, status string, durationSeconds float64) error {
	observability.SyncRuns.WithLabelValues(kind, status).Inc()
	observability.SyncDuration.WithLabelValues(kind).Observe(durationSeconds)
	if status == "success" {
		observability.LastSuccessfulSync.WithLabelValues(kind).Set(float64(time.Now().Unix()))
	}
	return nil
}

// client returns the shared Strava client, recreating it when the access
// token changed (e.g. after a rotation). AccessToken refreshes an expired
// token in place, so activities never stall on a stale credential.
func (a *Activities) client(ctx context.Context) (*strava.Client, error) {
	token, err := a.deps.Auth.AccessToken(ctx)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stravaClient == nil || a.clientToken != token {
		a.stravaClient = strava.NewClient(token)
		a.clientToken = token
		a.lastRateLimit = strava.RateLimitInfo{}
		a.lastRateLimitAt = time.Time{}
	}
	return a.stravaClient, nil
}

// recordRateLimit stores the latest rate limit snapshot for proactive checks
// on subsequent activity invocations.
func (a *Activities) recordRateLimit(info strava.RateLimitInfo) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastRateLimit = info
	a.lastRateLimitAt = time.Now()
}

// proactiveDeferral consults the last rate limit snapshot before making a
// request. Counters older than their budget window are discarded so a fresh
// window is not falsely throttled (usage is re-confirmed by the server on
// the next response headers, and 429s remain the hard backstop).
func (a *Activities) proactiveDeferral() *RateLimitDeferral {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lastRateLimitAt.IsZero() || a.lastRateLimit.Limit15Min == 0 {
		return nil
	}

	info := a.lastRateLimit
	now := time.Now()
	if now.Sub(a.lastRateLimitAt) > 15*time.Minute {
		info.Usage15Min = 0
		info.TimeUntil15MinReset = 0
	}
	if a.lastRateLimitAt.UTC().Day() != now.UTC().Day() {
		info.UsageDaily = 0
		info.TimeUntilDailyReset = 0
	}
	return DeferForRateLimit(info)
}

// withAdvisoryLock runs fn while holding a Postgres session advisory lock
// on a pinned connection (the lock is released on the same connection).
// It returns whether the lock was actually held while fn ran.
func withAdvisoryLock(ctx context.Context, sqlDB *sql.DB, key int64, fn func() error) (bool, error) {
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("pinning database connection for advisory lock: %w", err)
	}
	defer conn.Close()

	var acquired bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired); err != nil {
		return false, fmt.Errorf("acquiring advisory lock: %w", err)
	}
	if !acquired {
		return false, nil
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", key); err != nil {
			logging.Logger.Warn().Err(err).Msg("releasing advisory lock failed")
		}
	}()

	return true, fn()
}
