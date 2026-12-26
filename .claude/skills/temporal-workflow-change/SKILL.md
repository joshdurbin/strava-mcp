---
name: temporal-workflow-change
description: Use when adding or changing a Temporal workflow, activity, schedule, or retry/timeout policy in internal/temporal. Covers determinism, retry classification, history size, and the tests that must accompany the change.
---

# Changing Temporal workflows and activities

Read `docs/adr/0002`, `0003` first. Code lives in `internal/temporal/`.

## Rules
1. **Workflow code is deterministic.** No `time.Now`, `rand`, goroutines, map iteration for control flow, or I/O. Use `workflow.Now`, `workflow.Sleep`, `workflow.Go`. Side effects (metrics, DB, HTTP) belong in activities. `make lint` runs `workflowcheck`; it must be clean.
2. **Changing a deployed workflow's behaviour needs versioning.** Any change that alters the command sequence for in-flight runs requires `workflow.GetVersion` (or a new workflow name). Schedules reference workflow names as strings: never rename `Workflow*` constants. Add a replay test from a captured history alongside the change (ADR 0014); none exist yet because nothing has run in production.
3. **Non-retryable errors:** `sdktemporal.NewNonRetryableApplicationError(msg, errType, cause)` — message first, type second. Add the type to `NonRetryableErrorTypes` in `defaultActivityOptions`. (`NewApplicationError` is retryable and takes `(msg, type, details...)`; an earlier bug swapped the arguments.)
4. **Quota is a typed result, not an error.** Activities that call Strava return a `RateLimitDeferral`; the workflow sleeps (15-minute budget) or stops the day's work (daily budget). Never `time.Sleep` or block in an activity waiting for a window.
5. **Keep history small.** Pass counts/cursors between activities, not payloads. Long loops continue-as-new (`maxPagesPerRun`); inputs to such workflows are structs, and the schedule passes an explicit zero value (`ScheduleConfig.Args`).
6. **Every activity has a StartToClose timeout and a bounded retry policy**; long ones heartbeat and set `HeartbeatTimeout`.
7. **Activities are idempotent** (upserts) because they may run more than once.

## Required with the change
- Workflow tests in `workflows_test.go` using `testsuite` with mocked activities: the happy path, a deferral, a permanent error (assert it is attempted once), a transient error (retried).
- `make lint test`; if you changed schedules, `strava-mcp temporal schedule apply` is idempotent — update the schedule list in ADR 0002 and the README.
