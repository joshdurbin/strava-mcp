# 0005. Schema migrations run only in a dedicated hook Job

Status: Accepted (2026-12-25)

## Context

serve and worker initially ran goose on startup (and a `--skip-migrations` flag existed, unused by the chart). That races when pods start together, gives the "read-only" server DDL rights, and lets new code start against an old schema.

## Decision

`strava-mcp migrate up` is the only role that changes the schema. In Kubernetes it is a Helm `pre-install,pre-upgrade` hook Job, so the new schema is in place before the new serve/worker pods roll; the chart-rendered DB Secret it needs is an earlier-weight hook (the Job mounts no ServiceAccount token). goose runs under a Postgres session advisory lock so overlapping runs serialize. `serve`, `temporal worker`, and `auth bootstrap` call `EnsureSchemaCurrent` and exit with an error naming `migrate up` if migrations are pending. `--skip-migrations` was removed.

## Consequences

- (+) Predictable ordering; serve can use a read-only database role; no DDL races.
- (-) Local development needs an explicit `migrate up` once.
- Rollouts run the previous release's code against the new schema for a while: migrations must be additive for one release (drop/rename later). Migrations are forward-only.
