# Strava MCP

MCP server for querying Strava activities via LLMs. Designed with AI-first principles for natural language queries.

## Features

- Activities synced to Postgres (CloudNativePG) by Temporal workflows
- Single athlete: syncs one configured Strava athlete (`--athlete-id`) and rejects any other credentials
- Background delta sync, zone sync, athlete profile sync, and token rotation as Temporal schedules
- 16 intent-based MCP tools with AI-friendly insights
- Streamable HTTP at `/mcp` (stateless, what an MCP gateway federates), legacy HTTP/SSE at `/` (LM Studio), or stdio (Claude Desktop)
- Zone data sync (requires Strava Summit subscription)
- Prometheus metrics and Kubernetes health probes
- Helm chart for server, Temporal worker, and migration Job

## Requirements

- Go 1.26+
- Strava API credentials
- Postgres (CloudNativePG in cluster; any Postgres 16 locally)
- Temporal for background sync in cluster (see [charts/strava-mcp](charts/strava-mcp))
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

### 3. Migrate and authenticate (first run)

`migrate up` is the only command that changes the schema. `serve`, `temporal worker`
and `auth bootstrap` refuse to start against an out-of-date schema (they tell you to
run it), so a rolling deploy can never race on DDL.

```bash
export STRAVA_MCP_DATABASE_URL='postgres://user:pass@localhost:5432/strava?sslmode=disable'
./strava-mcp migrate up   # schema only; credentials never touch the database
./strava-mcp auth bootstrap --out-dir ~/.strava-mcp
```

This opens a browser window for Strava OAuth. Credentials are never stored in Postgres: choose where they go with `--kube-secret <name>` (patches the pre-created Kubernetes auth Secret via `kubectl`) or `--out-dir <dir>` (one file per key for local development; run the worker with `STRAVA_MCP_SECRETS_DIR=<dir>`). `auth bootstrap` is the only interactive command — the worker fails fast with an actionable error when the credential set is incomplete, and `serve` needs no Strava credentials at all.

## CLI Options

```
Usage:
  strava-mcp [flags]
  strava-mcp serve [flags]
  strava-mcp auth bootstrap [flags]
  strava-mcp migrate up [flags]
  strava-mcp temporal worker [flags]
  strava-mcp temporal schedule apply|list|terminate [flags]

Flags:
      --database-url string          Postgres database URL (prefer the projected secret file or STRAVA_MCP_DATABASE_URL; the flag is for local development)
  -h, --help                         help for strava-mcp
      --metrics-port int             Prometheus metrics port (0 serves /metrics on MCP port)
  -p, --port int                     MCP server port (0 for stdio mode) (default 8080)
      --sync-interval duration       activity delta-sync interval consumed by `temporal schedule apply` (default 15m0s)
      --token-refresh-interval duration   token-refresh interval consumed by `temporal schedule apply` (default 30m0s)
  -v, --verbose count                increase verbosity (-v for debug, -vv for trace with HTTP headers)

Temporal flags (worker + schedule subcommands):
      --temporal-address string      Temporal frontend address (default "localhost:7233", env TEMPORAL_ADDRESS)
      --temporal-namespace string    Temporal namespace (default "default", env TEMPORAL_NAMESPACE)
      --task-queue string            Temporal task queue (default "strava-mcp")
      --athlete-id int               Strava athlete ID to sync (required for the worker, env STRAVA_MCP_ATHLETE_ID)
```

### Temporal background sync

The server process is read-only: all background work (activity delta sync, zone
sync, token rotation) runs under Temporal. `temporal worker` polls a Temporal
task queue and runs `StravaSyncDelta`, `StravaZoneSync`, `StravaAthleteSync`
(profile + Strava totals), and `StravaTokenRefresh` workflows. The worker
syncs exactly one athlete (`--athlete-id`) and refuses credentials that belong
to anyone else. Temporal Schedules (not Kubernetes CronJobs)
trigger the workflows; `temporal schedule apply` is idempotent and creates or
updates all four schedules from the `--sync-interval` /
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

The database URL (`STRAVA_MCP_DATABASE_URL`) can be provided as a read-only file named after the key under the secrets directory (default `/run/secrets`, override with `STRAVA_MCP_SECRETS_DIR`); in the cluster the chart mounts the DB Secret there as a projected volume, and the environment variable takes precedence for local development. Strava credentials (`STRAVA_CLIENT_ID`, `STRAVA_CLIENT_SECRET`, `STRAVA_ACCESS_TOKEN`, `STRAVA_REFRESH_TOKEN`, `STRAVA_TOKEN_EXPIRES_AT`) are read by the worker from the Kubernetes auth Secret through the API (`--auth-secret`), or from key files in the secrets directory when no Secret is named. They are never stored in Postgres or mounted into pods. Secret values are never accepted via CLI flags and are never logged.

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

### Local development without sync

The `serve` path is read-only and stateless — it never calls the Strava API, so
pointing it at a Postgres database with existing data is already "offline
mode". Background sync only runs when you deploy a `temporal worker` with
Temporal schedules applied.

## Kubernetes

The Kubernetes deployment separates the read/query interface from the sync loop:

```text
strava-mcp serve         # MCP HTTP/SSE server (read-only), health probes, metrics
strava-mcp temporal worker   # delta sync, zone sync, token rotation (Temporal-scheduled)
strava-mcp migrate up    # schema migration (Helm hook Job; runs before serve/worker roll)
```

Create the required secrets. The auth Secret is **pre-created and deliberately
excluded from GitOps/Helm** (ADR 0004/0013): the chart only references it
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

Install with Helm (pin the image tag; `athlete.id` is the Strava athlete to sync):

```bash
helm upgrade --install strava-mcp charts/strava-mcp -f charts/strava-mcp/values-k3s.yaml \
  --set image.tag=sha-<short> --set athlete.id=<strava-athlete-id>
strava-mcp temporal schedule apply --temporal-address=<frontend:7233>   # once; idempotent
```

The migration Job runs first (Helm pre-install/pre-upgrade hook) and the server and worker
start only after it succeeds.

The chart creates:

- a server Deployment for MCP (streamable HTTP at `/mcp`, legacy SSE at `/`)
- a pre-install/pre-upgrade migration Job (plus the chart-rendered DB Secret it needs,
  as an earlier hook; see the chart README)
- a Service exposing `http` and `metrics` ports
- optional Ingress and ServiceMonitor
- optional Temporal worker Deployment (`temporalWorker.enabled`; start it and
  run `strava-mcp temporal schedule apply` to begin background sync)

The chart never renders Strava credentials or tokens from values; point it at
the pre-created auth Secret with `auth.existingSecret` (default name
`strava-mcp-auth`). The k3s profile at `charts/strava-mcp/values-k3s.yaml`
enables the worker with Pi-sized resources.

## Metrics

Prometheus metrics are available at `/metrics`. In Kubernetes the chart exposes them on the `metrics` service port. Enable Prometheus Operator discovery with:

```bash
helm upgrade --install strava-mcp charts/strava-mcp \
  --set metrics.serviceMonitor.enabled=true
```

The app exports Go/process metrics plus Strava sync counters, token refresh and secret-rotation counters, HTTP request metrics, and last successful sync timestamps. The Temporal worker additionally exports the Temporal SDK's client and worker metrics (poll/request latency, schedule-to-start latency, task failures) as `strava_mcp_*`.

## Container Images

Images publish to GitHub Container Registry from GitHub Actions:

```text
ghcr.io/joshdurbin/strava-mcp:<branch|tag|sha>
```

The Docker workflow builds a multi-arch (amd64 + arm64) image on pushes to `main` and version tags matching `v*`; pull requests build amd64 only and do not push. Tags are the branch name, the git tag, and `sha-<short>`. Pin a release or `sha-` tag in Helm: the default `IfNotPresent` pull policy will not re-pull a moving tag such as `main`. See the chart README for private-package pull secrets.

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
| `find_activities` | Unified activity search with special queries (latest/oldest/fastest/longest), filters (type/sport type/date), sorting, and `offset` paging |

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
| `get_athlete_profile` | Athlete profile plus Strava's recent / year-to-date / all-time totals (synced every 6h) |
| `get_fitness_form` | Estimated fitness / fatigue / form (CTL, ATL, TSB) from heart-rate-based daily load, with weekly samples and ramp rate |
| `get_athlete_zones` | Configured heart rate and power zone boundaries (needs the `profile:read_all` scope) |
| `get_gear` | Bikes and shoes with lifetime distance (from the profile snapshot) |
| `health` | Data freshness: activity count, newest activity, last writes, zone backfill progress |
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
make build           # Build binary
make test            # Run tests
make test-cover      # Run tests with coverage
make test-postgres   # Postgres-backed tests: auth, sync, migrations (skip without STRAVA_MCP_TEST_DATABASE_URL)
make test-integration # test-postgres + the build-tagged sync integration suite
make generate        # Regenerate sqlc code
make vet             # Run go vet
make lint            # go vet + Temporal workflowcheck (workflow determinism)
make helm-lint       # Lint the chart
make deps            # Tidy dependencies
```

### Database Migrations

Database migrations are managed with [goose](https://github.com/pressly/goose).
Migration files live in `sql/postgres/migrations/` as SQL files with
`-- +goose Up` and `-- +goose Down` annotations. Postgres is the only supported
engine.

Migrations never run implicitly. `strava-mcp migrate up` is the only command that
applies them (a Postgres advisory lock serializes concurrent runs); `serve`,
`temporal worker` and `auth bootstrap` only verify the schema is current and exit
with an error naming `migrate up` otherwise. In Kubernetes the chart runs it as a
pre-install/pre-upgrade hook Job, so the new version's schema is in place before the
new server and worker start. Migrations are forward-only and should stay compatible
with the previous release's code for the duration of a rollout (add columns/tables;
drop or rename in a later release).

## License

MIT
