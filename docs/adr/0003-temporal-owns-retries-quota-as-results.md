# 0003. Temporal owns retries; Strava quota is a typed result

Status: Accepted (2026-12-25)

## Context

The client used `retryablehttp` plus hand-rolled backoff, and ticker workers blocked in place when rate limited. Retrying inside the client hides failures from Temporal and multiplies attempts.

## Decision

The Strava client performs exactly one request per call and reports rate-limit headers on every response. Activity retry policies (5 attempts, exponential backoff) own transient retries; permanent 4xx errors are `NewNonRetryableApplicationError` with a type listed in `NonRetryableErrorTypes`. Rate limiting (100 requests/15 min, 1000/day) is **not an error**: activities return a `RateLimitDeferral` describing which budget is exhausted and when it resets; the workflow sleeps until the window resets, or stops the day's work at the daily budget. `retryablehttp` was removed.

## Consequences

- (+) One retry layer; quota behaviour is explicit, testable, and visible in workflow history.
- (-) Non-retryable errors must be constructed with the right argument order and registered by type; an earlier version had them swapped (fixed, covered by a test).
