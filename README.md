# Strava MCP

MCP server for querying Strava activities via LLMs. Designed with AI-first principles for natural language queries.

## Features

- Syncs activities from Strava API to SQLite locally or Postgres in Kubernetes
- Background workers for automatic token refresh and activity sync
- 11 intent-based MCP tools with AI-friendly insights
- HTTP/SSE transport (LM Studio) or stdio (Claude Desktop)
- Zone data sync (requires Strava Summit subscription)
- Prometheus metrics and Kubernetes health probes
- Helm chart for separate server, sync worker, migration, and import jobs

## Requirements

- Go 1.26+
- Strava API credentials
- SQLite for local use or Postgres for Kubernetes
- Strava Summit subscription (optional, for zone data)

## Setup

### 1. Get Strava API Credentials

1. Go to https://www.strava.com/settings/api
2. Create an application
3. Note the Client ID and Client Secret
4. Set Authorization Callback Domain to `localhost`

### 2. Build

```bash
make build
# or
go build -o strava-mcp .
```

### 3. Authenticate (first run)

```bash
./strava-mcp auth bootstrap
```

This opens a browser window for Strava OAuth. Credentials and tokens are stored in the SQLite database and refreshed automatically. `auth bootstrap` is the only interactive command — `serve`/`sync` fail fast with an actionable error when no auth state exists. In cluster deployments the token set lives in a pre-created Kubernetes auth Secret instead; `auth bootstrap --kube-secret <name>` can patch the token keys into it via `kubectl`.

## CLI Options

```
Usage:
  strava-mcp [flags]
  strava-mcp serve [flags]
  strava-mcp sync [flags]
  strava-mcp sync-once [flags]
  strava-mcp auth bootstrap [flags]
  strava-mcp migrate up [flags]
  strava-mcp migrate sqlite-to-postgres [flags]
  strava-mcp temporal worker [flags]
  strava-mcp temporal schedule apply|list|terminate [flags]

Flags:
      --database-url string          Postgres database URL
      --db string                    path to SQLite database file (default "strava_activities.db")
      --db-driver string             database driver: sqlite or postgres (default "sqlite")
  -h, --help                         help for strava-mcp
      --metrics-port int             Prometheus metrics port (0 serves /metrics on MCP port)
      --no-sync                      run MCP server only without Strava API sync (offline mode)
  -p, --port int                     MCP server port (0 for stdio mode) (default 8080)
      --skip-migrations              skip database migrations on startup
      --sync-interval duration       interval between activity syncs (default 15m0s)
      --token-refresh-interval duration   interval between token refresh checks (default 30m0s)
  -v, --verbose count                increase verbosity (-v for debug, -vv for trace with HTTP headers)

Temporal flags (worker + schedule subcommands):
      --temporal-address string      Temporal frontend address (default "localhost:7233", env TEMPORAL_ADDRESS)
      --temporal-namespace string    Temporal namespace (default "default", env TEMPORAL_NAMESPACE)
      --task-queue string            Temporal task queue (default "strava-mcp")
```

### Temporal background sync

`temporal worker` replaces the legacy in-process ticker workers: it polls a
Temporal task queue and runs `StravaSyncDelta`, `StravaZoneSync`, and
`StravaTokenRefresh` workflows. Temporal Schedules (not Kubernetes CronJobs)
trigger the workflows; `temporal schedule apply` is idempotent and creates or
updates all three schedules from the `--sync-interval` /
`--token-refresh-interval` flags:

```bash
# one-time (and safe on every deploy): create/update the schedules
strava-mcp temporal schedule apply

# run the worker (one Deployment replica per task queue consumer)
strava-mcp temporal worker
```

Quota handling follows a deferred-result state machine: on rate-limit
approach the activity returns *which* budget is exhausted and *when* it
resets; the workflow sleeps exactly until the window reset instead of
blocking in place, stops the day's work at the daily limit, and resumes after
the UTC midnight reset.

Secret settings (`STRAVA_MCP_DATABASE_URL` and the `STRAVA_CLIENT_*` /
`STRAVA_TOKEN` / `STRAVA_REFRESH_TOKEN` keys) can alternatively be provided
as read-only files — one file per key, named after the key — under the
secrets directory (default `/run/secrets`, override with
`STRAVA_MCP_SECRETS_DIR`). In the cluster the chart mounts the pre-created
Secrets as a projected volume at exactly that path; environment variables
take precedence and remain the local-dev path. Secret values are never
accepted via CLI flags and are never logged.

## MCP Client Configuration

### LM Studio (HTTP/SSE)

Run with default port:
```bash
./strava-mcp
```

Configure in LM Studio:
```json
{
  "mcpServers": {
    "strava": {
      "url": "http://127.0.0.1:8080/"
    }
  }
}
```

### Claude Desktop (stdio)

Run with stdio transport:
```bash
./strava-mcp --port 0
```

Configure in Claude Desktop (`claude_desktop_config.json`):
```json
{
  "mcpServers": {
    "strava": {
      "command": "/path/to/strava-mcp",
      "args": ["--port", "0"]
    }
  }
}
```

### Offline Mode

Run without Strava API connectivity (uses existing database):
```bash
./strava-mcp --no-sync
```

## Kubernetes

The Kubernetes mode runs the read/query interface and the Strava sync loop as separate processes:

```text
strava-mcp serve      # MCP HTTP/SSE server, health probes, metrics
strava-mcp sync       # token refresh, activity sync, zone sync
strava-mcp migrate up # one-time schema migration job
```

Create the required secrets. The auth Secret is **pre-created and deliberately
excluded from GitOps/Helm** (PLAN.md §3.2/§3.3): the chart only references it
and the worker rotates tokens against it. The database Secret is either
pre-created here or rendered by the chart from `postgres.databaseUrl`:

```bash
kubectl create secret generic strava-mcp-db \
  --from-literal=DATABASE_URL='postgres://user:pass@postgres:5432/strava?sslmode=disable'

kubectl create secret generic strava-mcp-auth \
  --from-literal=STRAVA_CLIENT_ID='...' \
  --from-literal=STRAVA_CLIENT_SECRET='...' \
  --from-literal=STRAVA_ACCESS_TOKEN='...' \
  --from-literal=STRAVA_REFRESH_TOKEN='...' \
  --from-literal=STRAVA_TOKEN_EXPIRES_AT='...'
```

The token keys can also be (re)generated from a workstation and patched into
the same Secret without touching the client-credential keys:

```bash
./strava-mcp auth bootstrap --kube-secret strava-mcp-auth --kube-namespace strava-mcp
```

Install with Helm:

```bash
helm install strava-mcp charts/strava-mcp
```

The chart creates:

- a server Deployment for MCP HTTP/SSE
- a sync Deployment with one replica
- a pre-install/pre-upgrade migration Job
- a Service exposing `http` and `metrics` ports
- optional Ingress, ServiceMonitor, and sync CronJob

The chart never renders Strava credentials or tokens from values; point it at
the pre-created auth Secret with `auth.existingSecret` (default name
`strava-mcp-auth`).

To use the sync worker as a CronJob instead of a long-running Deployment:

```bash
helm upgrade --install strava-mcp charts/strava-mcp \
  --set syncCronJob.enabled=true
```

### SQLite to Postgres Import

For a one-time local import:

```bash
./strava-mcp migrate sqlite-to-postgres \
  --sqlite-path ./strava_activities.db \
  --postgres-url "$STRAVA_MCP_DATABASE_URL"
```

For Kubernetes, the importer is a standalone, manually-run Job manifest (it is
intentionally **not** part of the chart — PLAN.md §5.2). Edit the placeholders
(image tag, namespace, Secret name, PVC claim) in `deploy/sqlite-import-job.yaml`,
then:

```bash
kubectl apply -f deploy/sqlite-import-job.yaml
kubectl logs -f job/strava-mcp-sqlite-to-postgres -n strava-mcp
kubectl delete job strava-mcp-sqlite-to-postgres -n strava-mcp  # when done
```

The target Postgres must already have the schema applied (chart migration Job).

## Metrics

Prometheus metrics are available at `/metrics`. In Kubernetes the chart exposes them on the `metrics` service port. Enable Prometheus Operator discovery with:

```bash
helm upgrade --install strava-mcp charts/strava-mcp \
  --set metrics.serviceMonitor.enabled=true
```

The app exports Go/process metrics plus Strava sync counters, token refresh counters, HTTP request metrics, and last successful sync timestamps.

## Container Images

Images publish to GitHub Container Registry from GitHub Actions:

```text
ghcr.io/joshdurbin/strava-mcp:<branch|tag|sha>
```

The Docker workflow publishes on pushes to `main` and version tags matching `v*`.

## Example Questions

Ask your LLM these questions - the MCP tools will be used automatically:

### Progress & Trends
- "Am I getting faster at running?"
- "How has my pace improved over the last 3 months?"
- "What's my distance trend this year?"

### Training Load
- "Am I overtraining?"
- "How does this week compare to my average?"
- "What's my weekly volume?"

### Personal Records
- "What are my PRs for cycling?"
- "What's my longest run ever?"
- "Show me my fastest activities"

### Activity Search
- "Show me my latest activity"
- "Find my longest rides this year"
- "What did I do last week?"

### Zone Analysis (Strava Summit required)
- "How much time do I spend in Zone 2?"
- "Analyze my heart rate zones"
- "Am I training at the right intensity?"

### Comparisons
- "Compare this month to last month"
- "How does this year compare to last year?"

### Weekly Summary
- "How was my week?"
- "What did I train this week?"

## Available Tools

### Activity Search

| Tool | Description |
|------|-------------|
| `find_activities` | Unified activity search with special queries (latest/oldest/fastest/longest), filters (type/date), and sorting |

### Aggregation & Summaries

| Tool | Description |
|------|-------------|
| `count_activities` | Activity counts with optional grouping by type/month/week |
| `get_training_summary` | Comprehensive training stats (distance, duration, pace, heartrate, calories, elevation) |
| `get_week_summary` | Current/last week breakdown with activities and totals |

### Analysis & Insights

| Tool | Description |
|------|-------------|
| `compare_periods` | Side-by-side comparison of two time periods with percentage changes |
| `analyze_progress` | Trend detection - answers "Am I getting faster?" |
| `check_training_load` | Weekly volume analysis - answers "Am I overtraining?" |
| `get_personal_records` | Personal bests across categories (fastest, longest, most calories) |

### Metrics

| Tool | Description |
|------|-------------|
| `get_metrics_summary` | Detailed metrics (distance/duration/speed/heartrate/calories/cadence/elevation) |

### Zones (Requires Strava Summit)

| Tool | Description |
|------|-------------|
| `get_activity_zones` | Heart rate and power zones for a specific activity |
| `analyze_zones` | Aggregated zone statistics with 80/20 training insights |

## Tool Response Format

All tools return structured responses with:
- **Data**: The requested information
- **Insights**: AI-friendly observations about the data
- **Suggested Actions**: Recommended follow-up tool calls

## Development

```bash
make build      # Build binary
make test       # Run tests
make test-cover # Run tests with coverage
make generate   # Regenerate sqlc code
make vet        # Run go vet
make deps       # Tidy dependencies
```

### Database Migrations

Database migrations are managed with [goose](https://github.com/pressly/goose). Migration files are in `sql/migrations/` as SQL files with `-- +goose Up` and `-- +goose Down` annotations.

SQLite migrations live in `sql/migrations/`. Postgres migrations live in `sql/postgres/migrations/`.

Migrations run automatically on startup unless `--skip-migrations` is set. In Kubernetes the Helm chart also runs `strava-mcp migrate up` as a pre-install/pre-upgrade hook.

## License

MIT
