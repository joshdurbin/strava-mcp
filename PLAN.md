# strava-mcp: architecture and operations

A single-athlete Strava MCP server on Kubernetes. One image, two long-running
Deployments (`serve`, `temporal worker`) and a migration hook Job. Postgres
(CloudNativePG) is the only store; Temporal owns all background work.
Migration history (SQLite era, importer, sentinel diffs) lives in git history
before the commit that replaced this file.

## 1. Runtime shape

| Role | Command | Writes DB? | Notes |
|---|---|---|---|
| migrate | `strava-mcp migrate up` | schema only | Helm pre-install/pre-upgrade hook Job; goose under an advisory lock, idempotent. The only role that changes the schema; finishes before serve/worker roll. |
| serve | `strava-mcp serve` | no | MCP over HTTP/SSE (or stdio), stateless, read-only queries. Exits if migrations are pending. |
| worker | `strava-mcp temporal worker` | yes | Temporal worker: sync, zones, athlete snapshot, token rotation. `/metrics` + `/healthz`. Exits if migrations are pending. |
| ops | `strava-mcp temporal schedule apply\|list\|terminate` | no | Idempotent schedule management; the chart never creates schedules. |
| ops | `strava-mcp auth bootstrap` | no | Workstation-only browser OAuth; patches the auth Secret. |

No TUI, no interactive prompts in any server path: missing config fails fast.

## 2. Single athlete

- `--athlete-id` / `STRAVA_MCP_ATHLETE_ID` (chart: `athlete.id`) is required by the worker; the chart refuses to render the worker without it.
- `VerifyAthlete` (cached per access token) runs first in the sync workflows; a mismatch is the non-retryable `StravaAthleteMismatch`. Activities carrying another athlete's ID are rejected.
- `athlete_snapshot` is a one-row table (`CHECK (singleton)`), so the database cannot hold two athletes' profiles.

## 3. Temporal design

Task queue `strava-mcp`; schedules (overlap policy SKIP):

| Schedule | Workflow | Cadence |
|---|---|---|
| `strava-mcp-sync-delta` | `StravaSyncDelta` | `--sync-interval` |
| `strava-mcp-zone-sync` | `StravaZoneSync` | `--sync-interval` |
| `strava-mcp-athlete-sync` | `StravaAthleteSync` | 6h |
| `strava-mcp-token-refresh` | `StravaTokenRefresh` | `--token-refresh-interval` |

Conventions to keep:

- **Temporal owns retries.** The Strava client makes exactly one request per call. Activity retry policies: 5 attempts, exponential backoff. Permanent failures use `NewNonRetryableApplicationError(msg, type, cause)` with the type listed in `NonRetryableErrorTypes` (`StravaClientError`, `StravaPremiumRequired`, `StravaAthleteMismatch`). Mind the argument order: `NewApplicationError(msg, type)`, not `(type, msg)`.
- **Quota is a typed result, not an error.** Activities return `RateLimitDeferral` (which budget, how long); workflows `workflow.Sleep` until the 15-minute window resets, and stop the day's work at the daily budget (next scheduled run resumes after UTC midnight). Limits: 100 req/15 min, 1000/day.
- **Only counts cross activity boundaries.** `SyncActivityPage` fetches and saves one page in a single activity (idempotent upsert), so history never carries activity bodies.
- **Bounded history.** `SyncDeltaWorkflow` continues-as-new every 20 pages with a `SyncDeltaInput` cursor. The watermark is derived from committed rows (48h overlap), so a crash replays from the last committed page.
- **Heartbeats** on zone batches (1 min heartbeat timeout).
- **Determinism checks.** CI runs `workflowcheck` on `internal/temporal`. Workflow tests (`workflows_test.go`) use the Temporal test environment with mocked activities.
- **Single token rotator.** `RefreshTokenIfNeeded` takes a Postgres advisory lock (a mutex only; no secrets in the DB), reloads the Secret under the lock, refreshes with Strava, and writes the new set back with a JSON Patch test-and-set on the `strava-mcp/token-generation` annotation (values base64-encoded). Activities read tokens through the Kubernetes API, so there is no projection lag. A rejected refresh token (Strava 4xx) is non-retryable and fails the run; a failed save after a successful refresh is logged at error level and counted (`strava_mcp_secret_rotations_total{status="error"}`) because the new refresh token then exists only in memory (re-run `auth bootstrap` if the next refresh is rejected).

## 4. Secrets

- DB URL: chart Secret `strava-mcp-db` or `postgres.existingSecret`.
- Strava credentials and tokens: pre-created `strava-mcp-auth` Secret, never rendered from Helm values (the schema rejects plaintext token fields), never mounted into pods, never stored in Postgres. The worker reads it through the Kubernetes API; its ServiceAccount gets `get`+`patch` on that Secret only (ADR 0013). Local development uses a directory of key files (`STRAVA_MCP_SECRETS_DIR`).
- The DB URL is a read-only projected file under `/run/secrets` (env fallback for local dev). Secrets are never flags and never logged.

## 5. Observability

Prometheus only (no OTel): `strava_mcp_*` app counters (sync runs/duration, activities fetched/saved, zone batches, token refreshes, secret rotations, last-success timestamps), HTTP request metrics on serve, and the Temporal SDK's client/worker metrics as `strava_mcp_*` on the worker (`internal/observability/temporal_metrics.go`; latencies are histograms in seconds). One ServiceMonitor covers both endpoints.

## 6. Deploying a fresh environment

1. Create the DB Secret and the auth Secret (`auth bootstrap --kube-secret ...` fills the tokens).
2. `helm install` with `athlete.id`, `temporalWorker.enabled=true` (see `values-k3s.yaml`). The migration hook runs first.
3. `strava-mcp temporal schedule apply` (against the Temporal frontend).
4. Verify: the first delta sync completes and `strava_mcp_last_successful_sync_timestamp_seconds` advances; `get_athlete_profile` returns data after the first athlete sync.

Rollback: `strava-mcp temporal schedule terminate`, then roll the chart/image back. Migrations are forward-only; there is no downgrade path to the SQLite era (recoverable only from git history, and its stale tokens must be re-bootstrapped).

## 7. Remaining work

- Integration tests for: concurrent rotators (exactly one patches the Secret), crash mid-sync (watermark unchanged, 48h overlap recovers), no-TTY startup smoke test.
- Unit test for `VerifyAthlete` (needs a token-store fake) and recorded-history replay tests.
- Re-capture the MCP tool contract against the live deployment and compare to the pre-migration outputs in git history.
- Optional: gear/segments tools only if live Strava calls from `serve` become acceptable (they would end the read-only property).
