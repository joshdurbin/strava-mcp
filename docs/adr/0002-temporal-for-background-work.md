# 0002. Temporal runs all background work; schedules are applied by the CLI

Status: Accepted (2026-12-25)

## Context

Delta sync, zone sync, and token refresh were `time.Ticker` loops inside the process. They had no durability, no visibility, and doubled as the server.

## Decision

All background work runs as Temporal workflows/activities on a dedicated worker Deployment. The `serve` process never syncs. Schedules (`strava-mcp-sync-delta`, `-zone-sync`, `-athlete-sync`, `-token-refresh`; overlap policy SKIP) are created idempotently by `strava-mcp temporal schedule apply`, **not** by the chart, so a Helm upgrade cannot silently recreate or reset them. Workflow names are stable strings the schedules reference. Workflows are kept deterministic (`workflowcheck` in CI) and tested with the Temporal test environment.

## Consequences

- (+) Durable, observable, restartable sync; quota waits are cheap timers.
- (-) Requires a Temporal cluster; schedule apply is a manual (idempotent) deploy step.
- Changing a deployed workflow's behaviour needs `workflow.GetVersion` or a new name.
