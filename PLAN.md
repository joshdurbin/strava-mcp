# Migration Plan: SQLite → CloudNativePG, Ticker Workers → Temporal, Single-Image k3s Deployment

**Status:** Approved plan (revised against actual repo state, 2026-12-23)
**Target:** k3s ARM64, single Go image, two Deployments (`strava-mcp-serve`, `strava-mcp-worker`), CloudNativePG Postgres, Temporal for scheduling.
**Scope:** Single athlete. Preserve the MCP tool contract exactly. SQLite importer stays one-shot and outside the production runtime path.

---

## 0. What already exists vs. what's missing

Much of this plan has already started in the working tree (uncommitted, on top of `6c19841`). Implementers must not redo this work — verify, finish, and commit it.

| Area | Status | Notes |
|---|---|---|
| Go 1.26.0 (`go.mod`) | ✅ Done | Plan drafts saying "Go 1.24.0" are stale. |
| pgx v5.11, goose v3.28, prometheus/client_golang v1.24 in `go.mod` | ✅ Done | |
| Postgres baseline migration `sql/postgres/migrations/202602201439_initial_schema.sql` | ⚠️ Done, **has a bug** | See §2.1 — `%W` week-numbering shim is wrong. |
| `sqlite-to-postgres` importer (`internal/cmd/migrate.go` + `internal/store`) | ⚠️ Exists, unproven | Hand-written `internal/store` coexists with sqlc-generated `internal/db` (SQLite). Drift risk — see §2.2. |
| `Dockerfile`, `.dockerignore` | ⚠️ Exists | Review against §5 checklist. |
| `charts/strava-mcp/` (deployment, service, migration-job, sqlite-migration-job, sync-deployment, sync-cronjob, ingress, servicemonitor, secrets, serviceaccount, NOTES.txt, _helpers.tpl) | ⚠️ Exists, **conflicts with plan** | Secrets-from-values violates §3; CronJob must be deleted at Temporal cutover (§4). |
| Temporal SDK, workflows, activities, `schedule apply` | ❌ Not started | **Critical path.** Zero temporal references under `internal/`, no SDK in `go.mod`. |
| `retryablehttp`, `modernc.org/sqlite` still direct deps | ❌ Not removed | retryablehttp can only be dropped after Step 4 ships; sqlite only after the importer is finalized and `internal/db` is off the SQLite engine. |
| `values.schema.json`, chart README, `values-k3s.yaml` | ❌ Missing | |
| Working tree hygiene | ✅ | In-flight work committed as `45f36dd`; Step 1 artifacts committed after. (In-tree now: §2.1 `%W` shim fix in the initial-schema migration + `internal/store/weekshim_test.go` sentinel tests — Step 2 work, uncommitted.) |

---

## 1. Step 1 — Baseline capture & dependency inventory

**Status: ✅ COMPLETE (2026-12-23).**

1. ✅ Committed in-flight work as `45f36dd` on branch `postgres-temporal-migration` (from `main` @ `6c19841`).
2. ✅ Golden MCP tool contract captured: `testdata/golden/golden-contract.json` (all **11** tools — not "20+"; CLAUDE.md is stale — with `tools/list` schemas and per-tool `tools/call` sample outputs), reproducible via `testdata/golden/dump_golden.py`. Baseline quirks to preserve-or-fix are documented in `testdata/golden/NOTES.md` (count_activities ignores `type`; `group_by:"month"` emits empty period; get_week_summary only accepts current/last; date-relative outputs pinned to 2026-12-23).
3. ✅ Dependency inventory: `retryablehttp v0.7.8` — removable only after Step 4 (Temporal replaces client retry loops). `modernc.org/sqlite` — removable only after the importer is finalized and `internal/db` is off the SQLite engine; also retained as a *test-only* dependency for the `%W` sentinel sweep (`internal/store/weekshim_test.go`). Neither removed in this step, per plan.
4. ✅ Baseline SQLite DB with real data (5,506 activities, 1,616 with zones, 1999-08-22 artifact row … 2026-04-18) copied to the scratch dir (`…/T/opencode/strava-baseline/baseline.db`, sha256 recorded in the golden file `_meta`) for §2.3 sentinel comparisons.

## 2. Step 2 — Postgres schema & query port (finish in-flight work)

### 2.1 BUG: `strftime` `%W` shim has wrong week semantics

`sql/postgres/migrations/202602201439_initial_schema.sql` emulates `strftime` with a shim mapping `%W` → `to_char(value, 'IYYY-"W"IW')` (ISO week). **These are not equivalent:**

- SQLite `%W`: week-of-year, 00-based, Monday-first; days before the first Monday are week `00`.
- ISO `IW`: 01-based, Thursday rule; Jan 1–3 can belong to the *previous* ISO year.

Late-December/early-January dates bucket differently and year-boundary labels disagree (e.g., `2024-12-30` is SQLite week `2024-W52`... no — SQLite gives `00`-based `52`, ISO gives `2025-W01`). `sql/queries.sql` (lines ~81–96, ~688–709) still feeds `strftime` for the weekly metric tools.

**Fix (concrete, required):** replace the shim with an explicit SQLite-`%W` implementation:

```sql
CREATE FUNCTION strftime_week(value timestamptz) ...
-- SQLite %W = floor((doy - (weekday_of_jan1_monday_offset)) / 7), 00-based, Monday-first:
--   extract(dow from date) → Mon=1..Sun=0
--   %W = (doy_of_year - (is_monday_jan1 ? 0 : 1) ... ) / 7  — implement as:
--   floor((extract(doy) - 1 + (7 - extract(isoy dow offset))) ... )
```

Simplest correct form: `to_char` cannot express it; compute directly:

```sql
-- 00-based Monday-first week number, SQLite %W semantics:
floor((extract(day from date '...'-date_trunc('year', ts)) -- day-of-year minus 1
       + extract(isodow from ts) - 1) / 7.0)  -- adjust so Monday=0 in week 1
```

Do not hand-wave this: the acceptance criterion is the sentinel comparison below, not eyeballed SQL.

Also: the migration currently DROPs the shim later — the weekly queries must be rewritten to call the corrected function (or have their week expressions ported natively) for all remaining uses.

### 2.2 Decide the store strategy (must be explicit)

Two code paths exist: sqlc-generated `internal/db` (engine: sqlite per `sqlc.yaml`) and hand-written `internal/store` (`pgx_question.go`). **The plan now mandates:** one canonical store. Pick one of:

- **Recommended:** keep `sqlc.yaml` but switch `engine: "postgres"`, point `schema:` at `sql/postgres/migrations/`, regenerate `internal/db` with pgx types, and port the 92 queries in `sql/queries.sql`. Delete `internal/store` once the importer no longer needs it (or keep the importer as its own throwaway module).
- Alternative: keep hand-written store and delete sqlc output. Not recommended — 92 queries with sqlc's typed generation is worth keeping.

Explicitly reject maintaining both.

### 2.3 Port & verify queries

- Port all 92 named queries. `strftime`/`%W` sites: lines ~81–96, ~688–709 (weekly metrics); review all others for SQLite-only functions (`datetime`, `julianday`, `IFNULL`, `GROUP_CONCAT`, boolean `=1` idioms).
- **Sentinel comparison test:** for the baseline SQLite DB and the imported Postgres DB, run every MCP tool query and diff results row-for-row. Include synthetic fixtures around year boundaries: `2023-12-31`, `2024-01-01`, `2024-12-29`–`2025-01-05` (leap-year + ISO-week edge), with activities on each day, asserting the weekly buckets match SQLite `%W` output computed from the original SQLite query (kept runnable in a test harness via `modernc.org/sqlite` *in tests only*).

## 3. Step 3 — Config, secrets, and non-interactive startup

### 3.1 No interactive startup

- `internal/cmd/run.go`: strip the OAuth browser flow and stdin prompts from the server/worker paths. Auth state must come from a pre-created Secret; if absent, fail fast with a clear error (no prompts, no browser).
- Keep the local OAuth helper as a separate dev-only command (`auth bootstrap`) run on a workstation, writing the token Secret via `kubectl`/`kubectl patch`.

### 3.2 Secrets as read-only volume files — never env/args

- Mount `DATABASE_URL`, Strava client credentials, and the rotating token set as projected volume files (`readOnly: true`). No env var interpolation, no CLI flags carrying secrets, no secrets in logs.
- **Token Secret is pre-created and excluded from GitOps.** The worker patches it via JSON Patch (test-and-set on a generation annotation, §4.3). The serve Deployment mounts it read-only.

### 3.3 Chart secrets conflict — required fix

`charts/strava-mcp/templates/secrets.yaml` currently renders `DATABASE_URL`, `STRAVA_CLIENT_SECRET`, `STRAVA_ACCESS_TOKEN`, `STRAVA_REFRESH_TOKEN`, `STRAVA_TOKEN_EXPIRES_AT` from Helm values. This violates the policy above and lets GitOps clobber the worker's rotated tokens.

- Delete the token/credential-from-values path from the chart (or gate it behind `auth.create` documented as dev-only, with the token Secret explicitly excluded from the Helm release in production values).
- `DATABASE_URL` may stay chart-managed if desired (static, non-rotating) — decide explicitly; document whichever you choose.

### 3.4 Advisory lock + file projection timing

- Single-writer token ownership: the worker takes a Postgres advisory lock for token refresh; only the lock holder writes.
- Strava refresh-token invalidation hazard: only one live rotator ever; a second rotator using a consumed refresh token would invalidate the pair.
- **Kubelet secret-sync latency:** projected Secret files can lag up to ~2 min (default sync period). The refresh path must poll the projected file for a new generation with an explicit budget (e.g., poll every 5s, give up at 150s, then defer — see §4.2 deferred-result machinery). Pin this budget in code as a named constant, not a magic number.

## 4. Step 4 — Temporal (the real critical path)

Nothing exists today: no SDK dep, no workflows, no `schedule apply`. The chart currently schedules sync via `sync-cronjob.yaml` + `sync-deployment.yaml`; those are deleted at cutover (§6).

### 4.1 Components

- Add `go.temporal.io/sdk` (server stays self-hosted; client-only dependency in this repo).
- **Workflows/activities:**
  - `SyncDeltaWorkflow` — one interval: fetch delta activities since watermark, upsert (commit page + cursor atomically, advance watermark only after the full interval completes; keep the 48h overlap note to cover Strava's late-upload gap).
  - `ZoneSyncWorkflow` — batched zone sync that spans multiple 15-min windows and pauses as the daily limit approaches.
  - `TokenRefreshWorkflow` (or activity inside the worker loop) — advisory lock, JSON Patch rotation with test on generation annotation.
- **Schedules (not CronJobs):** `schedule apply` cobra command creates/updates Temporal Schedules with typed workflows. Helm/README document the one-time apply; nothing in-cluster recreates them via GitOps drift.
- **Temporal-owned retries:** delete the client retry loop (`retryablehttp`) and hand-rolled backoff in `internal/strava/client.go`. Use Temporal retry policies (non-retryable on 4xx except 429; retryable on 5xx/network with exponential backoff). `retryablehttp` is removed from `go.mod` only here.

### 4.2 Quota state machine (best-specified part of the original plan — keep verbatim)

Strava limits: 100 req / 15-min window (windows reset at :00/:15/:30/:45), 1000/day (midnight UTC reset).

- `parseRateLimitHeaders()` reads `X-RateLimit-Limit` / `X-RateLimit-Usage` from every response (existing logic ported into an activity).
- On 429: compute wait via `timeUntilNext15MinWindow()` / `timeUntilMidnightUTC()`; return a **typed deferred result** (which budget, when to retry) rather than blocking-in-place or failing. The workflow sleeps exactly until the window resets and resumes.
- Track all four budgets (15-min used, 15-min limit, daily used, daily limit); stop the day's work when the daily limit is approached, resume next UTC day.
- Zone syncer continues across windows until daily limit, matching current behavior.

### 4.3 Token rotation flow

1. Read current token file (projected Secret) + generation annotation.
2. Acquire Postgres advisory lock (single rotator).
3. Refresh with Strava.
4. `kubectl`-free in-cluster path: JSON Patch the Secret with a test predicate on the generation annotation; if the test fails, re-read and retry once, then defer.
5. Wait for the projected file to reflect the new generation (budget per §3.4) before resuming sync — **never resume the sync writer with stale tokens.**

### 4.4 De-risking option (consider before big-bang)

If Temporal cluster readiness on the Pi-hosted k3s is the long pole: refactor the worker's quota state machine behind an interface (typed deferred results, persisted quota windows, single-writer token ownership) and run it under the existing CronJob first; acceptance tests in §7 then run earlier; swap the interface's driver to Temporal workflows as a follow-up. If the Temporal cluster already exists and is healthy (per plan references), go Temporal-first and treat §4 as the critical path.

## 5. Step 5 — Image, chart, and deployment

### 5.1 Dockerfile (review existing)

- Multi-stage, `CGO_ENABLED=0`, ARM64 + amd64 buildx, non-root USER, distroless or alpine base.
- Entrypoint selects role: `serve` (MCP, read-only DB creds) vs `worker` (Temporal client + writer creds). One image, two Deployments.
- After Step 4: `modernc.org/sqlite` must not be reachable from the production binary paths (importer is a separate one-shot; if it shares the binary, that's acceptable — it only runs as a Job — but verify no server/worker code path opens SQLite).

### 5.2 Chart completion

- Add `values.schema.json` (plan requires it; enforce types, required fields, and disallow plaintext token fields in the production schema).
- Add chart README (values reference, pre-created-Secret runbook, `schedule apply` instructions).
- Add `values-k3s.yaml` profile: ARM64, resource requests/limits sized for Pi k3s, single-replica serve + worker, local-path/default StorageClass assumptions.
- Serve Deployment: read-only Postgres creds; no write access.
- Worker Deployment: Temporal + Strava + writer creds; projected Secret volumes; readiness probe that doesn't depend on interactive startup.
- Keep `migration-job.yaml` (Goose `up` via `internal/cmd/migrate.go` or a goose entrypoint) as a pre-install/pre-upgrade hook or standalone Job — decide and document; it must be idempotent and safe to re-run.
- Delete `sync-cronjob.yaml` and `sync-deployment.yaml` at Temporal cutover; delete `sqlite-migration-job.yaml` from the production chart (importer stays as a manual kubectl-run Job manifest outside the chart, or a documented `make` target).
- Fix `secrets.yaml` per §3.3.

### 5.3 Observability

- `prometheus/client_golang` already vendored: expose `/metrics` on serve and worker (sync lag, watermark age, quota usage, token rotation success/deferral counts, Temporal workflow failure counters via SDK metrics).
- Keep `servicemonitor.yaml`; add worker metrics port + ServiceMonitor coverage.

## 6. Step 6 — Cutover & cleanup

1. Run `sqlite-to-postgres` importer against the production data snapshot; run sentinel comparison (§2.3) — all queries byte-identical.
2. Deploy new chart; verify serve tools against golden contract (§1.2).
3. `schedule apply`; verify first delta sync completes and watermark advances.
4. Delete CronJob (`kubectl delete -f sync-cronjob.yaml` equivalent via chart bump) **after** the first successful Temporal-synced interval — never let both run simultaneously (double-writer on the same rows; advisory lock covers tokens, not activities).
5. Remove `retryablehttp` from `go.mod`; run `make deps`, `make vet`, `make test`.
6. Remove SQLite engine from `sqlc.yaml`; regenerate; delete superseded code per §2.2 decision.
7. Retire `modernc.org/sqlite` from non-test imports (keep in `go.mod` as test-only if the sentinel harness needs it).
8. Commit everything; README updated with the new ops runbook (token bootstrap, schedule apply, rollback).

## 7. Acceptance tests

- Golden-file diff: all MCP tools, same inputs → same outputs, SQLite baseline vs Postgres.
- Week-boundary fixtures (§2.3) pass.
- 429 simulation (mock Strava returning 429 + headers): workflow defers, resumes exactly at window reset, never exceeds the 15-min or daily budget under replay.
- Token rotation: two concurrent worker replicas → exactly one rotator (advisory lock), Secret patched once, stale-projection deferral observed, no Strava refresh-token invalidation.
- Crash mid-sync: watermark unchanged until interval completes; 48h overlap recovers late-uploaded activities.
- No interactive path: start serve/worker with no TTY → runs or fails fast, never blocks on stdin/browser.

## 8. Rollback

- Keep the last-known-good SQLite binary + DB snapshot until Postgres has survived a full sync cycle + one token rotation.
- Rollback rule: **never resume the SQLite writer with stale tokens** — after any rollback that spans a token rotation, re-bootstrap tokens via the dev `auth bootstrap` command before restarting the old stack.
- Temporal schedules must be paused/deleted before falling back to the CronJob manifest (kept in git history) to avoid double-writers.