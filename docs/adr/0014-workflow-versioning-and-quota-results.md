# 14. Workflow changes are versioned; quota is a typed result everywhere

Status: Accepted (2026-12-25). Refines [0002](0002-temporal-for-background-work.md) and [0003](0003-temporal-owns-retries-and-quota.md).

## Context

A review of the code against the project skills found two gaps. `VerifyAthlete` reported quota pressure as a retryable error, so near the daily budget (or after a 429) it burned three attempts and failed the sync and zone workflows, contrary to ADR 0003. And although ADR 0002 and the `temporal-workflow-change` skill require versioning for behaviour changes, the repo has no `workflow.GetVersion` call and no replay test, so nothing would catch a change that breaks in-flight runs.

## Decision

- Every activity that calls Strava returns a typed `RateLimitDeferral` in its result for quota pressure (proactive check or 429). `VerifyAthlete` now does: the workflows sleep out a 15-minute deferral (at most `maxVerifyDeferrals` windows) or end the run quietly on a daily one. Errors are reserved for real failures.
- Zone sync surfaces 401/403 from Strava instead of logging and continuing, so a revoked credential fails the batch non-retryably rather than recording a "success" with nothing synced.
- Token refresh honours the activity context and a 30 s HTTP timeout; only 400/401/403 from the token endpoint are permanent, 429 and 5xx retry.
- Any change that alters the command sequence of a workflow with in-flight runs (new/removed/reordered activity or timer, changed input shape) must wrap the change in `workflow.GetVersion` and add a replay test from a captured history (`temporal workflow show --output json`, `worker.WorkflowReplayer`). The changes in this ADR itself were made before any such history existed in production; from the first deployment onward the rule applies.

## Consequences

- Replay tests are not written yet: there is no captured production history to replay. The first workflow change after the first real run must add one, and `temporal-workflow-change` lists it as required.
- `VerifyAthlete`'s signature changed (nil result became a struct); decoding an old null payload into the struct is safe.
