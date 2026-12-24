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
| Postgres baseline migration `sql/postgres/migrations/202602201439_initial_schema.sql` | ✅ Fixed 2026-12-23 | `%W` shim rewritten with SQLite-verified week semantics + tests; see §2.1. Verified against real Postgres 16. |
| `sqlite-to-postgres` importer (`internal/cmd/migrate.go` + `internal/store`) | ✅ Proven 2026-12-23 | Store decision recorded (§2.2) and the sqlc→postgres port landed (`16f8088`); the importer ran real baseline data (5,506 activities) into Postgres 16 inside the sentinel harness with a row-for-row query diff (§2.3). `internal/store` deleted at Step 6 (§6.6). |
| `Dockerfile`, `.dockerignore` | ⚠️ Exists | Review against §5 checklist. |
| `charts/strava-mcp/` (deployment, service, migration-job, temporal-worker, ingress, servicemonitor, secrets, serviceaccount, NOTES.txt, _helpers.tpl) | ✅ Done 2026-12-23 | Secrets-from-values fixed per §3.3; `values.schema.json` added (rejects plaintext token fields); worker Deployment added per §5.2; `sync-deployment.yaml`/`sync-cronjob.yaml` and the SQLite importer deleted at the Step 6 cutover. |
| Temporal SDK, workflows, activities, `schedule apply` | 🟡 In progress 2026-12-23 | `go.temporal.io/sdk` v1.53.0 landed; `internal/temporal` package (3 workflows, 7 activities, quota deferral types, advisory-lock token rotation, worker + `schedule apply/list/terminate` CLI) implemented and verified live against the k3s Temporal cluster (schedule create/update, workflow runs, activity retry policies). Temporal-owned retries landed (`retryablehttp` deleted from the client; 429s are typed deferrals; permanent 4xx are non-retryable ApplicationErrors). §4.3 JSON-Patch Secret rotation landed (commit 3): `internal/kube` minimal in-cluster client, generation-annotated test-and-set patch, projection wait, secret-rotator RBAC in the chart. |
| `retryablehttp`, `modernc.org/sqlite` still direct deps | 🟡 retryablehttp removed 2026-12-23 | `retryablehttp` dropped from `go.mod`/`go.sum` (Step 4 commit 2 — client now single-attempt; Temporal retry policies own transient retries). sqlite only after `internal/db` is off the SQLite engine; retained test-only for the `%W` sentinel sweep. |
| `values.schema.json`, chart README, `values-k3s.yaml` | ✅ Done 2026-12-23 | All three landed (§5.2): schema enforces types and rejects plaintext token fields; README covers values reference + Secret runbook + `schedule apply` + cutover order; `values-k3s.yaml` is the Pi profile (multi-arch image, worker enabled, legacy sync off). |
| Working tree hygiene | ✅ | In-flight work committed as baseline `45f36dd`; step work commits on top of it on `postgres-temporal-migration`. |

---

## 1. Step 1 — Baseline capture & dependency inventory

**Status: ✅ COMPLETE (2026-12-23).**

1. ✅ Committed in-flight work as `45f36dd` on branch `postgres-temporal-migration` (from `main` @ `6c19841`).
2. ✅ Golden MCP tool contract captured: `testdata/golden/golden-contract.json` (all **11** tools — not "20+"; CLAUDE.md is stale — with `tools/list` schemas and per-tool `tools/call` sample outputs), reproducible via `testdata/golden/dump_golden.py`. Baseline quirks to preserve-or-fix are documented in `testdata/golden/NOTES.md` (count_activities ignores `type`; `group_by:"month"` emits empty period; get_week_summary only accepts current/last; date-relative outputs pinned to 2026-12-23).
3. ✅ Dependency inventory: `retryablehttp v0.7.8` — removable only after Step 4 (Temporal replaces client retry loops). `modernc.org/sqlite` — removable only after the importer is finalized and `internal/db` is off the SQLite engine; also retained as a *test-only* dependency for the `%W` sentinel sweep (`internal/store/weekshim_test.go`). Neither removed in this step, per plan.
4. ✅ Baseline SQLite DB with real data (5,506 activities, 1,616 with zones, 1999-08-22 artifact row … 2026-04-18) copied to the scratch dir (`…/T/opencode/strava-baseline/baseline.db`, sha256 recorded in the golden file `_meta`) for §2.3 sentinel comparisons.

## 2. Step 2 — Postgres schema & query port (finish in-flight work)

### 2.1 ~~BUG: `strftime` `%W` shim has wrong week semantics~~ — FIXED 2026-12-23

**Resolution:** the shim in `sql/postgres/migrations/202602201439_initial_schema.sql` was rewritten:

- `%Y-W%W` now implements SQLite `%W` exactly (00-based, Monday-first, days before the year's first Monday are week `00`, calendar-year label — so `2024-12-30` → `2024-W53`, `2025-01-01` → `2025-W00`, where the old ISO `IYYY-"W"IW` shim said `2025-W01` for both).
- Formula (in the migration header): `offset = mod(8 - isodow(Jan 1), 7)`; `%W = floor((doy - offset + 6) / 7)`. Two gotchas hit and fixed during implementation, kept here so nobody "simplifies" them away:
  - PostgreSQL `mod()` takes the sign of the **dividend** (C-style), so `mod(1 - isodow, 7)` goes negative for every year whose Jan 1 is not a Monday and shifts buckets by a week. Use `mod(8 - isodow, 7)`.
  - goose splits migrations on `;` and does **not** understand `$$` bodies — function definitions are wrapped in `-- +goose StatementBegin/StatementEnd`.
- Timestamps are normalized `AT TIME ZONE 'UTC'` first: bucketing no longer depends on session TimeZone (SQLite compares UTC text).
- Unsupported formats now `RAISE EXCEPTION` instead of falling through to `to_char(value, format)` (which silently mis-renders SQLite format specifiers as PG patterns).
- Verified: `internal/store/weekshim_test.go` — golden year-boundary fixtures + a full 1970-01-01..2100-12-31 day sweep, run against real SQLite (`modernc.org/sqlite`, test-only per §2.3) **and** against real Postgres 16 (`STRAVA_MCP_TEST_DATABASE_URL=... go test -run TestWeekShimPostgres ./internal/store/`, or `make test-postgres`). Weekly queries keep calling `strftime('%Y-W%W', start_date)`, which now resolves correctly on both engines.

### 2.2 Decide the store strategy (must be explicit)

Two code paths exist: sqlc-generated `internal/db` (engine: sqlite per `sqlc.yaml`) and hand-written `internal/store` (`pgx_question.go`). **The plan now mandates:** one canonical store. Pick one of:

- **Recommended:** keep `sqlc.yaml` but switch `engine: "postgres"`, point `schema:` at `sql/postgres/migrations/`, regenerate `internal/db` with pgx types, and port the 92 queries in `sql/queries.sql`. Delete `internal/store` once the importer no longer needs it (or keep the importer as its own throwaway module).
- Alternative: keep hand-written store and delete sqlc output. Not recommended — 92 queries with sqlc's typed generation is worth keeping.

Explicitly reject maintaining both.

**Decision (2026-12-23): the recommended option is adopted.** `sqlc.yaml` switches to `engine: "postgres"` with `schema:` at `sql/postgres/migrations/` (goose markers stripped into a sqlc-parseable schema file); `internal/db` is regenerated with pgx types and the 92 queries in `sql/queries.sql` are ported per §2.3. `internal/store` + the `pgx_question.go` `?`-placeholder shim become transitional — they exist only to keep the legacy dual-driver serve path and the `sqlite-to-postgres` importer running until the port lands, and are deleted in Step 6 (§6.6). Maintaining both is explicitly rejected; no new code may target `internal/store` after this decision.

**Implementation notes (2026-12-23, port landed in `16f8088`):**
- sqlc v1.31 parses the goose migration file natively as the schema — no extracted schema file was needed (the plan's "goose markers stripped" step turned out to be unnecessary).
- Codegen target is `sql_driver: "github.com/lib/pq"` → stdlib `database/sql` output (`DBTX`, `sql.NullX` types), *not* pgx-native types. The sentinel harness and the transitional serve path exercise the `pgx_question.go` `$N` pass-through; a pgx-native regen is deferred to Step 6 cutover (§6.6) together with deleting `internal/store`.
- The 167 `?` placeholders were renumbered to `$N`; the 5 search queries collapsed from per-filter params to one placeholder each via the `(col = $N OR $N IS NULL)` pattern. **The operand order is load-bearing:** Postgres resolves parameter types left-to-right and rejects a bare `$N IS NULL` before any typed comparison ("could not determine data type of parameter"); typed-comparison-first prepares cleanly on Postgres 16 and is semantically identical on SQLite (verified via `PREPARE` and the sentinel diff).

### 2.3 Port & verify queries

- Port all 92 named queries. `strftime`/`%W` sites: lines ~81–96, ~688–709 (weekly metrics); review all others for SQLite-only functions (`datetime`, `julianday`, `IFNULL`, `GROUP_CONCAT`, boolean `=1` idioms).
- **Sentinel comparison test:** for the baseline SQLite DB and the imported Postgres DB, run every MCP tool query and diff results row-for-row. Include synthetic fixtures around year boundaries: `2023-12-31`, `2024-01-01`, `2024-12-29`–`2025-01-05` (leap-year + ISO-week edge), with activities on each day, asserting the weekly buckets match SQLite `%W` output computed from the original SQLite query (kept runnable in a test harness via `modernc.org/sqlite` *in tests only*).
- **Week-shim groundwork landed 2026-12-23** (§2.1): `internal/store/weekshim_test.go` carries the year-boundary/leap-day golden fixtures (SQLite ground truth via `modernc.org/sqlite`) and the 1970–2100 full-day sweep, plus a Postgres-gated variant (`STRAVA_MCP_TEST_DATABASE_URL`, `make test-postgres`). The full 92-query sentinel diff still requires the ported queries + an imported Postgres DB (§2.2/§6.1).
- ✅ **Sentinel harness landed 2026-12-23** (`internal/cmd/sentinel_test.go`, `make test-sentinel`): all **85 read queries × 2 parameter variants** ("nulls" exercises every `$N IS NULL` branch + Postgres inference; "populated" uses values drawn from the data) run on the baseline SQLite snapshot and on Postgres holding the same imported data (via the real `migrateSQLiteToPostgres` path), diffed row-for-row through a reflection-driven normalizer. **Result: 170/170 pass**; only residual diffs are tie orderings in queries without a deterministic tiebreaker (tolerated and logged). Run: `make test-sentinel STRAVA_MCP_SENTINEL_SQLITE=/path/to/baseline.db` (needs the `strava-mcp-pgtest` container or any `STRAVA_MCP_TEST_DATABASE_URL`).

  Baseline quirks the harness had to neutralize (all verified empirically, all documented in the test header):
  - The snapshot stores timestamps as Go `time.Time.String()` text, which SQLite `strftime` cannot parse (NULL) — the documented golden-contract empty-weeks quirk. The harness copies the snapshot and rewrites timestamp columns to RFC3339 text (bound as strings — see next point) before comparing, so engines are compared on query *semantics*, not storage artifacts.
  - **modernc binds `time.Time` driver args as legacy `time.String()` text**, not RFC3339. The original system only worked because storage and bind formats matched; against ISO-normalized storage that binding silently drops rows (text compare, `'T' > ' '`). The harness routes every SQLite handle through a test-only driver wrapper that re-binds `time.Time` args as RFC3339Nano strings.
  - Cross-engine float SUM/AVG order-of-summation noise (~1e-12 relative) is tolerated via 9-significant-digit comparison; `:many` results compare as ordered first, then as sorted multiset.

## 3. Step 3 — Config, secrets, and non-interactive startup

### 3.1 ~~No interactive startup~~ — FIXED 2026-12-23

- `internal/cmd/run.go`: strip the OAuth browser flow and stdin prompts from the server/worker paths. Auth state must come from a pre-created Secret; if absent, fail fast with a clear error (no prompts, no browser).
- Keep the local OAuth helper as a separate dev-only command (`auth bootstrap`) run on a workstation, writing the token Secret via `kubectl`/`kubectl patch`.

**Implementation (2026-12-23):**
- `ensureAuthenticated` is now strictly non-interactive: env-provided `STRAVA_*` tokens (pre-created auth Secret via envFrom) take precedence and are persisted to the database; otherwise stored DB credentials are used; otherwise the process exits with an actionable error naming `auth bootstrap` and the required env vars. `--force-reauth`, `promptForCredentials`, `isNonInteractive`, and the in-band `runOAuthFlow` are deleted.
- `openConfiguredStore` fails fast when `--db-driver=postgres` has no connection string (`--database-url` / `STRAVA_MCP_DATABASE_URL`), so a misconfigured deployment can never silently fall back to an empty local SQLite file.
- New `strava-mcp auth bootstrap` (workstation-only): runs the browser OAuth flow, saves tokens+client config to the configured database, and optionally patches the token triple (`STRAVA_ACCESS_TOKEN`/`STRAVA_REFRESH_TOKEN`/`STRAVA_TOKEN_EXPIRES_AT`) into the pre-created auth Secret via `kubectl patch --patch-file` (merge patch leaves client-credential keys untouched; payload written to a 0600 temp file so tokens never appear in process args). Flags: `--kube-secret`, `--kube-namespace`, `--kube-context`.
- README updated (bootstrap-first-run flow, k8s Secret patch note, flags list).

### 3.2 ~~Secrets as read-only volume files — never env/args~~ — FIXED 2026-12-23

- Mount `DATABASE_URL`, Strava client credentials, and the rotating token set as projected volume files (`readOnly: true`). No env var interpolation, no CLI flags carrying secrets, no secrets in logs.
- **Token Secret is pre-created and excluded from GitOps.** The worker patches it via JSON Patch (test-and-set on a generation annotation, §4.3). The serve Deployment mounts it read-only.

**Implementation (2026-12-23):**
- `internal/cmd/secrets.go`: `resolveSetting(key)` reads `STRAVA_MCP_DATABASE_URL`, `STRAVA_CLIENT_ID/SECRET`, and the three token keys from one-file-per-key files under the secrets directory (default `/run/secrets`, override `STRAVA_MCP_SECRETS_DIR`), falling back to the process environment for local dev. Values are trimmed and never logged. Unit-tested; verified end-to-end (`migrate up` connects using the file-provided URL).
- Chart: new `strava-mcp.secretVolume`/`secretVolumeMount` helpers render a read-only projected volume at `/run/secrets` (db Secret key → `STRAVA_MCP_DATABASE_URL`, auth Secret's five keys → same-named files; both sources `optional: true` so a missing Secret surfaces as a clear app fail-fast, not a stuck pod). Wired into the server Deployment, sync Deployment, sync CronJob, and migration Job; all `secretKeyRef` env injections and the sync `envFrom` removed. `deploy/sqlite-import-job.yaml` switched to the same file projection.
- `migrate sqlite-to-postgres` now resolves the target URL from flag → secret file → env (previously the env/secret path was never read — the `deploy/` job manifest's URL injection was dead weight; fixed as a side effect).
- `--database-url` flag kept for dev convenience only; help text says so and the chart never passes it.
- ✅ Landed with commit 3: worker-side JSON Patch test-and-set against the token Secret (§4.3) and the §3.4 projection-timing poll budget (`internal/temporal/secretrotation.go`).

### 3.3 ~~Chart secrets conflict — required fix~~ — FIXED 2026-12-23

`charts/strava-mcp/templates/secrets.yaml` used to render `DATABASE_URL`, `STRAVA_CLIENT_SECRET`, `STRAVA_ACCESS_TOKEN`, `STRAVA_REFRESH_TOKEN`, `STRAVA_TOKEN_EXPIRES_AT` from Helm values, violating the §3.2 policy and letting GitOps clobber the worker's rotated tokens.

**Resolution:**

- The token/credential-from-values path is **deleted** (`auth.create`, `auth.clientId`, `auth.clientSecret`, `auth.accessToken`, `auth.refreshToken`, `auth.tokenExpiresAt` are gone from values and templates). The chart only *references* the pre-created token Secret via `auth.existingSecret` (default `<fullname>-auth`); `values.schema.json` rejects any plaintext token field.
- **Explicit decision — `DATABASE_URL` stays chart-managed** (static, non-rotating): rendered from `postgres.databaseUrl` when set; `postgres.existingSecret` remains the escape hatch to keep it out of GitOps entirely. Documented in `values.yaml` and the `secrets.yaml` header.
- Remaining §3.2/§3.3 work lives in §3.1/§3.4 (run.go env-token path, projected-volume mounts, advisory lock) — tracked there, not here.

### 3.4 Advisory lock + file projection timing

- Single-writer token ownership: the worker takes a Postgres advisory lock for token refresh; only the lock holder writes.
- Strava refresh-token invalidation hazard: only one live rotator ever; a second rotator using a consumed refresh token would invalidate the pair.
- **Kubelet secret-sync latency:** projected Secret files can lag up to ~2 min (default sync period). The refresh path must poll the projected file for a new generation with an explicit budget (e.g., poll every 5s, give up at 150s, then defer — see §4.2 deferred-result machinery). Pin this budget in code as a named constant, not a magic number.

## 4. Step 4 — Temporal (the real critical path)

**Status: ✅ COMPLETE (2026-12-23).** `internal/temporal` package + worker + `schedule apply` CLI verified end-to-end against the live k3s Temporal cluster (namespace `default`; schedules `strava-mcp-sync-delta` / `strava-mcp-zone-sync` / `strava-mcp-token-refresh`, overlap policy SKIP); client-side retry machinery removed in favour of Temporal retry policies + typed quota deferrals; §4.3 Secret JSON-Patch rotation implemented with unit tests. The chart-side worker deployment (§5) landed, and the legacy `sync-cronjob.yaml`/`sync-deployment.yaml` were deleted at the Step 6 cutover — Temporal is now the only sync path.

### 4.1 Components

- ✅ Add `go.temporal.io/sdk` v1.53.0 (client-only). Note: v1.53 has **no root package** — import `go.temporal.io/sdk/{client,worker,workflow,temporal}` subpackages. Overlap enum is `enums/v1.SCHEDULE_OVERLAP_POLICY_SKIP`; not-found checks use `errors.As(err, &*serviceerror.NotFound)`.
- ✅ `SyncDeltaWorkflow` / `ZoneSyncWorkflow` / `TokenRefreshWorkflow` with explicit names + typed activity retry policies (5 attempts, exponential backoff, non-retryable `StravaPremiumRequired`). Watermark derived from committed rows (advances only as pages commit; 48h overlap kept); zone workflow mirrors legacy batch loop (batch 25, break on short batch, 500ms inter-batch pause, stop at daily limit, sticky premium flag). Quota waits are `workflow.Sleep` on typed deferred results, never activity retries.
- ✅ Schedules via `strava-mcp temporal schedule apply|list|terminate` (idempotent Describe→Update / create-on-NotFound); nothing in-cluster recreates them.
- ✅ Temporal-owned retries (2026-12-23, commit 2): `retryablehttp` + hand-rolled backoff deleted from `internal/strava/client.go` — the client now performs exactly one request per call, updates rate-limit state on every response, and surfaces 429s as the typed `ErrRateLimited`. `FetchActivityPage`/`SyncZoneBatch` convert quota exhaustion into typed deferrals (success payload) and permanent 4xx (except 429/402) into non-retryable `StravaClientError` ApplicationErrors; 5xx/network errors retry under the workflow retry policies (5 attempts, exponential backoff, `NonRetryableErrorTypes: StravaPremiumRequired + StravaClientError`). `retryablehttp` removed from `go.mod`/`go.sum`. Legacy in-process workers keep working via `WaitForRateLimit` (blocking, pre-fetch) and their existing 429 wait-and-continue loops.

### 4.2 Quota state machine (best-specified part of the original plan — keep verbatim)

**Status: ✅ implemented (2026-12-23).** `parseRateLimitHeaders` runs on every response (`Client.do`), 429s become typed `RateLimitDeferral` success payloads that the workflow sleeps on (`workflow.Sleep` until the exact window reset), all four budgets are tracked per response (`Activities.lastRateLimit` snapshot with proactive pre-request checks), and daily-limit deferrals stop the day's work until the next UTC midnight.

Strava limits: 100 req / 15-min window (windows reset at :00/:15/:30/:45), 1000/day (midnight UTC reset).

- `parseRateLimitHeaders()` reads `X-RateLimit-Limit` / `X-RateLimit-Usage` from every response (existing logic ported into an activity).
- On 429: compute wait via `timeUntilNext15MinWindow()` / `timeUntilMidnightUTC()`; return a **typed deferred result** (which budget, when to retry) rather than blocking-in-place or failing. The workflow sleeps exactly until the window resets and resumes.
- Track all four budgets (15-min used, 15-min limit, daily used, daily limit); stop the day's work when the daily limit is approached, resume next UTC day.
- Zone syncer continues across windows until daily limit, matching current behavior.

### 4.3 Token rotation flow

**Status: ✅ Implemented (2026-12-23, commit 3).** Decision: **no client-go** — `internal/kube` is a ~270-line hand-rolled in-cluster REST client (net/http only) doing GET + JSON-Patch PATCH on one Secret, matching the repo's lean HTTP style; revisit client-go only if needs grow (watch, retries, auth refresh).

1. ✅ Read the current Secret via the API server (base64 data decoded; generation annotation from `metadata.annotations`).
2. ✅ Acquire Postgres advisory lock (single rotator). The Secret patch happens **after** the lock releases — DB is canonical and the patch carries its own test predicate, so the projection wait never holds the lock.
3. ✅ Refresh with Strava, store in DB, then reload tokens from the DB and JSON-Patch the Secret (reconciles-on-every-tick heals a Secret left behind by a crash between the DB write and the previous patch).
4. ✅ `kubectl`-free in-cluster path: JSON Patch with a test predicate on `strava-mcp/token-generation` (whole annotations map added when absent, per RFC 6902 parent rules); on 409/422 re-read and retry once, then defer as a typed `RotationPending` result. Rotation runs on every token-refresh tick, not just on refresh.
5. ✅ Wait for the projected file to reflect the new access token (5s poll / 150s budget per §3.4) before declaring success; timeout is another typed deferral. `TokenRefreshWorkflow` sleeps `Pending.Wait` and re-runs the idempotent activity (bounded at 10 rounds, then a non-retryable ApplicationError so a stuck run surfaces instead of blocking the SKIP schedule forever).

Chart: `templates/secret-rotator-rbac.yaml` grants the ServiceAccount `get`+`patch` on the auth Secret only (`resourceNames`-scoped, `auth.rotateSecret` gate). Worker config: `--auth-secret` / `STRAVA_MCP_AUTH_SECRET` (empty = rotation disabled, local dev). Legacy CLI path (`--kube-secret` kubectl merge-patch bootstrap) untouched.

### 4.4 De-risking option (consider before big-bang)

If Temporal cluster readiness on the Pi-hosted k3s is the long pole: refactor the worker's quota state machine behind an interface (typed deferred results, persisted quota windows, single-writer token ownership) and run it under the existing CronJob first; acceptance tests in §7 then run earlier; swap the interface's driver to Temporal workflows as a follow-up. If the Temporal cluster already exists and is healthy (per plan references), go Temporal-first and treat §4 as the critical path.

## 5. Step 5 — Image, chart, and deployment

### 5.1 Dockerfile (review existing)

**Status: ✅ Complete (2026-12-23).** Multi-stage, `CGO_ENABLED=0`, distroless `static-debian12:nonroot`, non-root USER, single binary with role subcommands (`serve` / `temporal worker` / `migrate up` / `auth bootstrap`) — one image, separate Deployments. `WORKDIR /` + `COPY sql /sql` is required: goose loads migrations via repo-relative `os.DirFS`. Multi-arch in CI (`docker.yml`: qemu + `platforms: linux/amd64,linux/arm64`). The legacy `sync` role and the importer Job are gone (Step 6); `modernc.org/sqlite` retired from every buildable import path (§6.7).

### 5.2 Chart completion

- ✅ Add `values.schema.json` (added 2026-12-23: enforces types/required fields; `additionalProperties: false` and a token-field-free `auth` block reject plaintext credentials/tokens).
- ✅ Add chart README (added 2026-12-23: values reference, pre-created-Secret runbook, `schedule apply` instructions, cutover order).
- ✅ Add `values-k3s.yaml` profile (added 2026-12-23: Pi-sized resources, single-replica serve + worker, in-cluster Temporal frontend address, legacy sync off; image is multi-arch so no arch values).
- Serve Deployment: read-only Postgres creds; no write access. ✅
- ✅ Worker Deployment (2026-12-23): `temporal-worker.yaml` (gated `temporalWorker.enabled`, default false until cutover) + worker metrics Service; projected Secret volumes; readiness probe on the metrics `/healthz`, which starts only after auth + Temporal connect (never interactive). Worker `--auth-secret` defaults to the same pre-created auth Secret the projection mounts; rotation RBAC per §4.3.
- ✅ Keep `migration-job.yaml` as a pre-install/pre-upgrade hook Job (decided + documented in the chart README; goose `Up` is idempotent by version tracking, re-runs are no-ops).
- ✅ Delete `sqlite-migration-job.yaml` from the production chart (done 2026-12-23). `sync-cronjob.yaml` and `sync-deployment.yaml` deleted at the cutover (2026-12-23, §6.4).
- ✅ Fix `secrets.yaml` per §3.3 (done 2026-12-23, see §3.3).

### 5.3 Observability

- ✅ 2026-12-23: worker serves `/metrics` + `/healthz` on `temporalWorker.metricsPort` (started after Temporal connect so readiness is meaningful); added `strava_mcp_secret_rotations_total{status=patched|pending|error}` for §4.3 rotation outcomes; existing counters cover sync runs/lag (`last_successful_sync_timestamp_seconds`), quota deferrals surface as Temporal workflow state; Temporal SDK metrics report workflow/activity failure counts.
- ✅ Keep `servicemonitor.yaml`; worker metrics Service carries the selectorLabels the ServiceMonitor selects on, so one ServiceMonitor covers server + worker endpoints via their `metrics` ports (2026-12-23).

## 6. Step 6 — Cutover & cleanup

**Status: ✅ COMPLETE on the code side (2026-12-23).** Decision: **starting over,
not porting data** — a fresh Postgres database is imported from scratch by the new
stack, so the importer/sentinel comparison steps lose their purpose and the legacy
stack is removed outright. Items 1–3 below are voided; item 4 reduces to deleting
the chart template (there is no live CronJob to preserve).

1. ~~Run `sqlite-to-postgres` importer against the production data snapshot; run
   sentinel comparison (§2.3) — all queries byte-identical.~~ **Voided 2026-12-23**
   (starting over; no data ported).
2. ~~Deploy new chart; verify serve tools against golden contract (§1.2).~~
   **Voided** — golden capture used the SQLite-era store; the contract is
   re-verifiable post-deploy but the migration does not gate on it.
3. ~~`schedule apply`; verify first delta sync completes and watermark advances.~~
   **Deferred to post-deploy ops** (live-cluster verification belongs to the fresh
   rollout, not the code migration).
4. ✅ 2026-12-23: legacy sync surface deleted — `sync-cronjob.yaml`,
   `sync-deployment.yaml`, `sync`/`syncCronJob` values (values.yaml,
   values.schema.json, values-k3s.yaml), and `--db-driver`/`STRAVA_MCP_DATABASE_DRIVER`
   plumbing stripped from `deployment.yaml`, `migration-job.yaml`, `temporal-worker.yaml`.
5. ~~Remove `retryablehttp` from `go.mod`; run `make deps`, `make vet`, `make test`.~~ Done early 2026-12-23 in Step 4 commit 2 (client retry machinery deleted along with the dependency).
6. ✅ 2026-12-23: `internal/store` deleted (dual-driver shim retired); sqlc targets
   `sql/postgres/migrations/` with `sql_driver: github.com/lib/pq` as the
   database/sql-family marker (no regen needed — generated code is DBTX-based);
   `internal/db/open.go` opens pgx stdlib + goose migrations; `sql/schema.sql` and
   `sql/migrations/` (SQLite-era goose tree) deleted; `internal/workers` (ticker
   workers), `internal/cmd/migrate.go` (importer), `internal/cmd/sentinel_test.go`,
   and `deploy/sqlite-import-job.yaml` deleted; `--db`/`--db-driver`/`--no-sync`
   flags and the `sync`/`sync-once` commands removed from the CLI.
7. ✅ 2026-12-23: `modernc.org/sqlite` fully retired — no buildable import path
   references it (`go list -deps` incl. `-tags integration` is clean); it remains in
   `go.mod` only as an indirect test-graph entry of goose itself. The ported
   `internal/auth` storage tests and the build-tagged `internal/sync` integration
   test now run against Postgres gated on `STRAVA_MCP_TEST_DATABASE_URL`
   (`make test-postgres` / `make test-integration`).
8. ✅ 2026-12-23: README rewritten around the new ops runbook (fresh-Postgres
   deploy, auth bootstrap, schedule apply, rollback), chart README/NOTES updated,
   CLAUDE.md architecture section replaced; `make build vet test`, `helm lint`, and
   the Postgres-backed test suites all green.

## 7. Acceptance tests

Status (2026-12-23): not yet formally executed; scoping updated for the
starting-over decision (fresh Postgres, no SQLite baseline, legacy stack deleted).

- ~~Golden-file diff: all MCP tools, same inputs → same outputs, SQLite baseline vs Postgres.~~ **Voided** (SQLite baseline retired with Step 6). Replacement: re-capture the tool contract against the fresh Postgres deployment and eyeball against the pre-migration outputs recorded in git history.
- Week-boundary fixtures (§2.3): week semantics were SQLite-verified in Step 2; the sentinel harness that proved query equivalence is deleted. Remaining check: week-boundary queries against the fresh deployment return sane groupings.
- 429 simulation (mock Strava returning 429 + headers): workflow defers, resumes exactly at window reset, never exceeds the 15-min or daily budget under replay. **Not yet run** — runnable as a unit/integration test with an httptest mock; natural next coding task.
- Token rotation: two concurrent worker replicas → exactly one rotator (advisory lock), Secret patched once, stale-projection deferral observed, no Strava refresh-token invalidation. **Not yet run** — JSON-Patch mechanics are unit-tested; the concurrency scenario is not.
- Crash mid-sync: watermark unchanged until interval completes; 48h overlap recovers late-uploaded activities. **Not yet run** — needs the Temporal test environment.
- No interactive path: start serve/worker with no TTY → runs or fails fast, never blocks on stdin/browser. **Not yet run** — cheap smoke test.

## 8. Rollback

Updated for the starting-over world (2026-12-23): the SQLite stack no longer
exists in this repo, so classic binary/DB rollback is not available — the
migration is forward-only at the code level.

- The pre-migration stack (binary at tag/commit `45f36dd`-era + SQLite snapshot) remains recoverable from git history and is the only rollback target. Never resume it with stale tokens: after any rollback that spans a token rotation, re-bootstrap via `strava-mcp auth bootstrap` before starting the old stack.
- If the new deployment misbehaves but the schema is intact: `strava-mcp temporal schedule terminate`, then roll the chart/image back. Temporal schedules must be terminated before any fallback to the legacy CronJob manifest (kept in git history) to avoid double-writers.
- There is no in-place downgrade path between Postgres and SQLite (no importer ships). Rollback to SQLite means re-pointing the old binary at its old snapshot file, which will be stale by exactly the downtime window.