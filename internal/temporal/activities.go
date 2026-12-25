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

	"github.com/joshdurbin/strava-mcp/internal/auth"
	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/kube"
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
// fast instead of burning attempts on a permanent error (PLAN.md §4.1).
const ClientErrorType = "StravaClientError"

// AthleteMismatchErrorType is the non-retryable error type raised when the
// credentials belong to a different athlete than the configured one. Retrying
// can never fix it, and syncing would pollute the single-athlete database.
const AthleteMismatchErrorType = "StravaAthleteMismatch"

// tokenRefreshWindow mirrors the legacy TokenRefresher: refresh when the
// access token expires within this window.
const tokenRefreshWindow = 10 * time.Minute

// tokenAdvisoryLockKey is the Postgres session advisory lock key used to
// serialize token rotation across worker replicas (PLAN.md §4.3).
const tokenAdvisoryLockKey int64 = 0x537472617661 // "Strava"

// ActivityDeps bundles everything the activity implementations need.
type ActivityDeps struct {
	// Queries runs the sqlc-generated database queries; SQL is the same
	// pool exposed for the advisory-lock session pinning (§4.3).
	Queries *db.Queries
	SQL     *sql.DB
	Storage *auth.Storage

	// AthleteID is the one Strava athlete this deployment syncs. Required:
	// the worker refuses to sync credentials belonging to anyone else.
	AthleteID int64

	// SecretRotation configures the §4.3 Kubernetes auth-Secret rotation.
	// The zero value (Enabled=false) disables it for local development.
	SecretRotation SecretRotationConfig

	// NewKubeRuntime overrides how the kube.Runtime is constructed
	// (tests inject a Runtime pointed at a fake API server). Nil means
	// kube.New with the configured namespace/API server.
	NewKubeRuntime func(kube.Config) (*kube.Runtime, error)
}

// SyncPageResult is the success payload of SyncActivityPage. Only counts
// cross the activity boundary (never activity bodies), keeping workflow
// history small. Quota exhaustion is reported through Deferral (a typed
// deferred result), not an error, so the workflow can sleep exactly until
// the budget window resets and retry the same page (PLAN.md §4.2).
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

	kubeOnce sync.Once
	kubeRT   *kube.Runtime
	kubeErr  error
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
// failure.
func (a *Activities) VerifyAthlete(ctx context.Context) error {
	if a.deps.AthleteID <= 0 {
		return sdktemporal.NewNonRetryableApplicationError("athlete id is not configured", AthleteMismatchErrorType, nil)
	}

	client, err := a.client()
	if err != nil {
		return fmt.Errorf("obtaining access token: %w", err)
	}

	a.mu.Lock()
	verified := a.verifiedToken == a.clientToken && a.verifiedToken != ""
	a.mu.Unlock()
	if verified {
		return nil
	}

	if deferral := a.proactiveDeferral(); deferral != nil {
		// Retryable: the activity retry policy backs off; quota waits
		// belong to the page activities, but never spend the last request.
		return fmt.Errorf("verifying athlete deferred: %s", deferral.String())
	}

	athlete, rateLimit, err := client.FetchAthlete(ctx)
	a.recordRateLimit(rateLimit)
	if err != nil {
		return classifyAPIError(fmt.Errorf("fetching athlete: %w", err))
	}
	if athlete.ID != a.deps.AthleteID {
		return sdktemporal.NewNonRetryableApplicationError(
			fmt.Sprintf("credentials belong to athlete %d, configured athlete is %d", athlete.ID, a.deps.AthleteID),
			AthleteMismatchErrorType, nil)
	}

	a.mu.Lock()
	a.verifiedToken = a.clientToken
	a.mu.Unlock()
	return nil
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
// for the MCP server's get_athlete_profile tool. It costs two API requests
// and doubles as athlete verification: the profile ID must match the
// configured athlete before anything is written.
func (a *Activities) SyncAthleteSnapshot(ctx context.Context) (AthleteSnapshotResult, error) {
	if a.deps.AthleteID <= 0 {
		return AthleteSnapshotResult{}, sdktemporal.NewNonRetryableApplicationError("athlete id is not configured", AthleteMismatchErrorType, nil)
	}
	if deferral := a.proactiveDeferral(); deferral != nil {
		return AthleteSnapshotResult{Deferral: deferral}, nil
	}

	client, err := a.client()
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
	}); err != nil {
		return AthleteSnapshotResult{}, fmt.Errorf("saving athlete snapshot: %w", err)
	}
	return AthleteSnapshotResult{Synced: true}, nil
}

// SyncActivityPage fetches one page (200 activities) of the athlete's
// activity list and upserts it, page being 1-based and afterEpoch filtering
// activities starting after that Unix epoch (0 = no time filter). Fetch and
// save share one activity so only counts travel through workflow history.
// Replays are safe because the upsert is idempotent (PLAN.md §4.1).
//
// Before hitting the API it consults the last rate limit snapshot so we do
// not burn requests into an exhausted window; after fetching it returns a
// typed deferral when the response headers show we are approaching either
// budget (the fetched page is still saved).
func (a *Activities) SyncActivityPage(ctx context.Context, page int, afterEpoch int64) (SyncPageResult, error) {
	if deferral := a.proactiveDeferral(); deferral != nil {
		logging.Logger.Info().Str("deferral", deferral.String()).
			Int("page", page).
			Msg("activity fetch deferred before request - rate limit budget exhausted")
		return SyncPageResult{Deferral: deferral}, nil
	}

	client, err := a.client()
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
// deferred results per PLAN.md §4.2), everything else is an error for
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

	client, err := a.client()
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
// (PLAN.md §4.1: Temporal owns retries). 4xx responses other than 429/402 -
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

// RefreshTokenIfNeeded refreshes the stored Strava tokens when the access
// token expires within 10 minutes (matching the legacy TokenRefresher), then
// reconciles the projected auth Secret with the canonical database tokens
// (PLAN.md §4.3). On Postgres the rotation is serialized with a session
// advisory lock held on a pinned connection, so concurrent worker replicas
// cannot rotate twice.
//
// Secret reconciliation runs after the lock is released: the database is the
// canonical store, and the Secret patch carries its own test predicate on
// the generation annotation, so the (potentially slow) projection wait must
// not hold the rotation lock.
func (a *Activities) RefreshTokenIfNeeded(ctx context.Context) (TokenRefreshResult, error) {
	result := TokenRefreshResult{}
	var refreshed bool
	acquired, err := withAdvisoryLock(ctx, a.deps.SQL, tokenAdvisoryLockKey, func() error {
		tokens, err := a.deps.Storage.LoadTokens()
		if err != nil {
			return fmt.Errorf("loading tokens for refresh check: %w", err)
		}

		expiresAt := time.Unix(tokens.ExpiresAt, 0)
		if time.Until(expiresAt) >= tokenRefreshWindow {
			logging.Logger.Debug().Dur("expires_in", time.Until(expiresAt).Round(time.Second)).Msg("token still valid")
			return nil
		}

		clientConfig, err := a.deps.Storage.LoadClientConfig()
		if err != nil {
			return fmt.Errorf("loading client config for refresh: %w", err)
		}

		newTokens, err := auth.RefreshAccessToken(clientConfig.ClientID, clientConfig.ClientSecret, tokens.RefreshToken)
		if err != nil {
			observability.TokenRefreshes.WithLabelValues("error").Inc()
			return fmt.Errorf("refreshing token: %w", err)
		}

		if err := a.deps.Storage.SaveTokens(newTokens); err != nil {
			observability.TokenRefreshes.WithLabelValues("error").Inc()
			return fmt.Errorf("saving refreshed tokens: %w", err)
		}

		observability.TokenRefreshes.WithLabelValues("success").Inc()
		logging.Logger.Info().
			Str("new_expires_at", time.Unix(newTokens.ExpiresAt, 0).Format(time.RFC3339)).
			Msg("token refreshed successfully")
		refreshed = true
		return nil
	})
	if err != nil {
		return result, err
	}
	if !acquired {
		logging.Logger.Info().Msg("token refresh skipped - another worker holds the rotation lock")
		return result, nil
	}
	result.Refreshed = refreshed

	if !a.deps.SecretRotation.Enabled {
		return result, nil
	}

	// Reconcile the auth Secret with the canonical DB tokens. Re-read from
	// the database so the patch always carries exactly what the lock just
	// committed. This also heals a Secret left behind by a crash between
	// the database write and the previous Secret patch.
	tokens, err := a.deps.Storage.LoadTokens()
	if err != nil {
		return result, fmt.Errorf("loading tokens for Secret reconciliation: %w", err)
	}
	patched, pending, err := a.rotateSecret(ctx, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt)
	status := "patched"
	switch {
	case err != nil:
		status = "error"
	case pending != nil:
		status = "pending"
	}
	observability.SecretRotations.WithLabelValues(status).Inc()
	if err != nil {
		return result, err
	}
	result.SecretPatched = patched
	result.Pending = pending
	if pending != nil {
		logging.Logger.Warn().
			Str("reason", pending.Reason).
			Dur("retry_in", pending.Wait).
			Msg("token rotation pending - workflow will defer and re-run")
	}
	return result, nil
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
// token changed (e.g. after a rotation). GetValidAccessToken refreshes an
// expired token in place, so activities never stall on a stale credential.
func (a *Activities) client() (*strava.Client, error) {
	token, err := a.deps.Storage.GetValidAccessToken()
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

// kubeClient returns the lazily-constructed Kubernetes runtime used for
// auth-Secret rotation, or an error when Secret rotation is disabled or the
// in-cluster credentials are missing.
func (a *Activities) kubeClient() (*kube.Runtime, error) {
	if !a.deps.SecretRotation.Enabled {
		return nil, errors.New("secret rotation is disabled (set STRAVA_MCP_AUTH_SECRET to enable)")
	}
	a.kubeOnce.Do(func() {
		if a.deps.NewKubeRuntime != nil {
			a.kubeRT, a.kubeErr = a.deps.NewKubeRuntime(kube.Config{
				Namespace:    a.deps.SecretRotation.Namespace,
				APIServerURL: a.deps.SecretRotation.APIServerURL,
			})
			return
		}
		a.kubeRT, a.kubeErr = kube.New(kube.Config{
			Namespace:    a.deps.SecretRotation.Namespace,
			APIServerURL: a.deps.SecretRotation.APIServerURL,
		})
	})
	if a.kubeErr != nil {
		return nil, fmt.Errorf("setting up the Kubernetes client for secret rotation: %w", a.kubeErr)
	}
	return a.kubeRT, nil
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
