---
name: go-testing
description: Use when writing or changing Go tests in this repo: which libraries, how to stub queries and Strava, Temporal workflow tests, DB tests, and what every new tool or activity needs covered.
---

# Testing in this repo

## Libraries
- Standard `testing` plus **testify**: `require` for must-pass steps (setup, errors), `assert` for the value checks after it. New tests use testify; older plain `t.Errorf` tests are converted when touched, not in bulk.
- `go-cmp` is not a dependency; compare structs field by field or with `assert.Equal`.
- Temporal: `testsuite.WorkflowTestSuite` test environment, activities mocked with `env.OnActivity` (see `internal/temporal/workflows_test.go`). Never a real Temporal server.
- HTTP: `net/http/httptest` on loopback only. No test reaches the internet, Strava, or the cluster.
- No BDD frameworks, no generated mock frameworks.

## Rules
- **No sleeps, no real clocks.** Inject `Now`/`Wait`/`Poll` (see `auth.Manager`) or use the Temporal test clock; a goroutine plus `time.Sleep` to simulate another process is replaced by doing the effect inside the stub.
- **Stub only what the handler calls.** Embed the interface in a small struct (nil: an unstubbed call panics and flags an unintended query), as `fnQuerier` in `internal/server/handlers_test.go` and `athleteStub` in `athlete_test.go`. Do not write a full mock of `Querier`.
- **Every MCP tool/resource/prompt covers:** data present, no rows (message, not error), query error (returned wrapped, matched with `ErrorIs`), and each filter that changes which query runs (type, offset, ...). `registration_test.go` pins the tool/resource/prompt counts and description shape: update it when you add one.
- **Every activity that calls Strava covers:** success, 429 -> typed `RateLimitDeferral` (never an error), permanent 4xx -> non-retryable `ApplicationError` of a type listed in `NonRetryableErrorTypes`, 5xx/network -> retryable. Workflow tests assert the workflow sleeps on a 15-minute deferral and stops quietly on a daily one.
- **Pure logic is tested directly** (`activityLoad`, `computeForm`, `BuildTokenPatch`): table-driven where there are several cases, with the boundary and the clamp.
- **Secrets:** fakes that hold Kubernetes Secret data must enforce base64 on `data` and JSON-Patch `test` ops (`internal/auth/store_test.go`); a permissive fake once hid a plaintext-in-`data` bug.
- **Postgres tests** run only with `STRAVA_MCP_TEST_DATABASE_URL` set (`make pgtest-up test-postgres test-integration`), isolate with a schema or truncate, and skip otherwise. SQL changes are verified against real Postgres, not just `sqlc generate`: placeholder typing (`$N IS NULL`) only fails at runtime.
- **Race detector:** `make test-race` runs in `make check` and CI. A new goroutine needs a test that would fail under `-race` if it shared state unsafely.

## Not yet covered (do not assume it is)
- Temporal **replay** tests (need a captured production history; ADR 0014).
- Anything against real Strava, Temporal, or k3s. Say so when reporting results; do not describe loopback tests as end-to-end.

## Before reporting done
`make test-race`, `make check`, and `make test-integration` when SQL or sync code changed. Report failures with the output, and say which suites were skipped.
