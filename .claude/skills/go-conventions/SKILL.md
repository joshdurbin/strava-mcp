---
name: go-conventions
description: Use when writing or reviewing any Go code in this repo: error handling, context use, logging, testing, and dependency choices.
---

# Go conventions for this repo

- **Errors:** wrap with `%w` and context (`fmt.Errorf("loading tokens: %w", err)`); compare with `errors.Is/As`, never `==` on wrapped errors. Sentinel errors for conditions callers branch on (`ErrRateLimited`, `db.ErrSchemaOutOfDate`). Do not log and return the same error.
- **Context:** first parameter, propagated to every DB/HTTP call; no `context.Background()` in request paths. Use `context.WithoutCancel` only for cleanup that must outlive cancellation (see the advisory-lock release).
- **No interactive paths** in serve/worker: missing config fails fast with an actionable message; never block on stdin or a browser.
- **Secrets:** the DB URL via `resolveSetting` (projected file, env fallback); Strava credentials only via `auth.TokenStore` (Kubernetes Secret or local dir), never Postgres, never flags, never logged.
- **Dependencies:** prefer the standard library and what is already in `go.mod`; justify new modules (we skipped client-go, tally, and OpenTelemetry on purpose — see ADRs 0004/0013, 0007).
- **Interfaces:** define them where used and keep them small (`AthleteQuerier`), not wide mock-everything interfaces.
- **Tests:** see the `go-testing` skill for libraries and per-tool/activity coverage. Summary: table-driven where it helps; no network and no sleeps (use fake clocks/`testsuite`); DB tests are gated on `STRAVA_MCP_TEST_DATABASE_URL` and isolate with a schema (`internal/db/open_test.go`); `t.Chdir` for repo-relative paths.
- **Before pushing:** `gofmt -l`, `go vet ./...`, `make lint` (workflowcheck), `make test`, `make test-postgres` when touching DB code, `sqlc diff` when touching SQL, `helm lint` when touching the chart.
