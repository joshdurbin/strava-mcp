# Architecture decision records

Short records of decisions that shaped this system. New ones: copy the format below, take the next number, and never rewrite history — supersede instead.

Format: **Context**, **Decision**, **Consequences**. Status is *Accepted* unless noted.

| # | Decision |
|---|---|
| [0001](0001-postgres-replaces-sqlite.md) | Postgres (CloudNativePG) replaces SQLite; no data port |
| [0002](0002-temporal-for-background-work.md) | Temporal runs all background work; schedules are applied by the CLI |
| [0003](0003-temporal-owns-retries-quota-as-results.md) | Temporal owns retries; Strava quota is a typed result |
| [0004](0004-secrets-and-token-rotation.md) | Secrets are pre-created and projected; tokens rotate via JSON Patch under an advisory lock (partly superseded by 0013) |
| [0005](0005-migrations-run-only-in-hook-job.md) | Schema migrations run only in a dedicated hook Job |
| [0006](0006-single-athlete-scope.md) | The deployment syncs exactly one athlete |
| [0007](0007-prometheus-only-metrics.md) | Prometheus-only metrics; Temporal SDK metrics via a small adapter |
| [0008](0008-sqlc-database-sql-pgx.md) | sqlc over database/sql with the pgx stdlib driver |
| [0009](0009-postgres-for-search-no-opensearch.md) | Search stays in Postgres; no OpenSearch |
| [0010](0010-one-image-multiple-roles-ghcr.md) | One multi-arch image, role chosen by subcommand, published to GHCR |
| [0011](0011-read-only-server-no-live-strava-tools.md) | The MCP server is read-only and serves synced data only |
| [0012](0012-postgres-strftime-compat-shim.md) | Keep SQLite-flavoured strftime queries behind a Postgres shim |
| [0013](0013-credentials-only-in-kubernetes-secret.md) | Strava credentials live only in the Kubernetes Secret, read through the API |
| [0014](0014-workflow-versioning-and-quota-results.md) | Workflow changes are versioned; quota is a typed result everywhere |
