# strava-mcp Helm chart

Deploys the Strava MCP server and (optionally) the Temporal worker that runs
background sync. Designed around the secrets policy in ADR 0004/0013:

- **The chart never renders Strava credentials or tokens.** They live in a
  pre-created Secret that is deliberately excluded from GitOps/Helm; the chart
  only references it and the worker rotates tokens against it.
- `DATABASE_URL` is static and non-rotating, so it *may* stay chart-managed
  (`postgres.databaseUrl`) or be kept out of GitOps entirely
  (`postgres.existingSecret`).

## Image (GHCR)

`.github/workflows/docker.yml` builds a multi-arch (amd64 + arm64) image and
pushes it to `ghcr.io/<owner>/strava-mcp` using the built-in `GITHUB_TOKEN`
(no secrets to configure) on pushes to `main` and `v*` tags. Tags: branch name, git tag (`v0.1.0`),
the bare version (`0.1.0`, which is the chart's default `image.tag`), and
`sha-<short>`. Pull requests build amd64 only and do not push.

- Pin `image.tag` to a release tag or `sha-<short>`; the default
  `IfNotPresent` pull policy will not re-pull a moving tag like `main`.
- The first push creates the package **private**. Either make it public (GitHub
  → Packages → strava-mcp → Package settings → Change visibility), or give k3s
  a read token (a PAT with `read:packages`) and reference it. The pull secret
  is applied to the server, worker, and migration Job:

```sh
kubectl create secret docker-registry ghcr-pull \
  --docker-server=ghcr.io --docker-username=<github-user> \
  --docker-password=<PAT with read:packages>
helm upgrade --install strava-mcp charts/strava-mcp ... \
  --set 'imagePullSecrets[0].name=ghcr-pull'
```

## Install

```sh
# Prerequisite: the auth Secret exists (see runbook below).
helm upgrade --install strava-mcp charts/strava-mcp \
  --set postgres.databaseUrl="postgres://user:pass@host:5432/strava_mcp?sslmode=disable" \
  --set image.tag=v0.1.0
```

For the Pi k3s cluster use the bundled profile:

```sh
helm upgrade --install strava-mcp charts/strava-mcp -f charts/strava-mcp/values-k3s.yaml \
  --set athlete.id=<your-strava-athlete-id> \
  --set image.tag=sha-<short-commit>
```

## Pre-created auth Secret (runbook)

Create it out-of-band — never commit it:

```sh
kubectl create secret generic strava-mcp-auth \
  --from-literal=STRAVA_CLIENT_ID=... \
  --from-literal=STRAVA_CLIENT_SECRET=... \
  --from-literal=STRAVA_ACCESS_TOKEN=... \
  --from-literal=STRAVA_REFRESH_TOKEN=... \
  --from-literal=STRAVA_TOKEN_EXPIRES_AT=...
```

- All five keys are required. The worker reads them through the Kubernetes API
  (not a mounted volume), so rotated tokens are visible immediately; the Secret
  is never mounted into any pod and credentials are never stored in Postgres
  (ADR 0013).
- Reference a different name with `auth.existingSecret`.
- Initial tokens: run `strava-mcp auth bootstrap --kube-secret strava-mcp-auth
  --kube-namespace <ns>` on a workstation. It patches all five keys (base64)
  and resets the generation annotation. Afterwards the Temporal worker's
  token-rotation activity keeps the Secret current: it refreshes under a
  Postgres advisory lock and writes back with a test-and-set on the
  `strava-mcp/token-generation` annotation.
- If a refresh succeeds at Strava but the Secret write fails, the new refresh
  token exists only in memory and the old one may be consumed. The worker logs
  an error and increments `strava_mcp_secret_rotations_total{status="error"}`;
  if the next refresh is rejected, re-run `auth bootstrap`.
- The chart renders a Role scoped to that one Secret (`get`+`patch`,
  `resourceNames`) whenever `temporalWorker.enabled`.

## Install ordering

The migration Job is a `pre-install`/`pre-upgrade` hook, which Helm runs
before ordinary release resources exist. The chart-rendered DB Secret it
depends on is therefore a hook too (weight `-10`, ahead of the Job). The Job
needs no ServiceAccount: it and `serve` mount no API token, and only the worker
uses the chart ServiceAccount (the one bound to the auth-Secret Role). `serve` and `temporal worker` never migrate; they exit with a
clear error if the schema is behind, so the hook Job is the single place the
schema changes. Consequence: the DB Secret is not deleted by `helm uninstall`
(use `postgres.existingSecret` to keep it outside the release).

## Temporal worker & schedules

Background sync runs under Temporal (ADR 0002), not in the chart:

1. Set `athlete.id` (the one Strava athlete to sync; the chart refuses to
   render the worker without it) and `temporalWorker.enabled=true` (and check `temporalWorker.address` —
   the default is the in-cluster k3s Temporal frontend).
2. Apply the managed schedules **once** (idempotent; create-or-update):

   ```sh
   kubectl exec deploy/<release>-temporal-worker -- \
     strava-mcp temporal schedule apply \
     --temporal-address=temporal-frontend.temporal.svc.cluster.local:7233 \
     --auth-secret=strava-mcp-auth
   ```

   Or from any host with frontend access:

   ```sh
   strava-mcp temporal schedule apply --temporal-address=...
   strava-mcp temporal schedule list
   ```

3. Background sync runs exclusively under Temporal: the legacy ticker sync
   (Deployment + CronJob) was deleted at the cutover (ADR 0002).

## Values reference

| Key | Default | Description |
| --- | --- | --- |
| `replicaCount` | `1` | Server replicas. |
| `image.repository` / `image.tag` / `image.pullPolicy` | ghcr repo / chart appVersion / `IfNotPresent` | Image (multi-arch amd64+arm64). |
| `serviceAccount.create` / `.name` / `.annotations` | `true` / `""` / `{}` | ServiceAccount used by the worker only (binds the secret-rotator Role). |
| `postgres.existingSecret` / `databaseUrlKey` / `databaseUrl` | `""` / `DATABASE_URL` / `""` | Chart-managed DB URL, or reference a pre-created Secret. |
| `athlete.id` | `0` | Strava athlete ID to sync; required when `temporalWorker.enabled`. |
| `auth.existingSecret` | `""` (→ `<fullname>-auth`) | Pre-created Strava credentials/token Secret (never rendered). |
| `server.port` / `server.metricsPort` | `8080` / `9090` | MCP HTTP + Prometheus ports. |
| `temporalWorker.enabled` | `false` | Deploy the Temporal worker. |
| `temporalWorker.replicaCount` | `1` | Worker replicas. |
| `temporalWorker.address` | `temporal-frontend.temporal.svc.cluster.local:7233` | Temporal frontend. |
| `temporalWorker.namespace` / `taskQueue` | `default` / `strava-mcp` | Temporal namespace / task queue. |
| `temporalWorker.metricsPort` | `9090` | Worker /metrics + /healthz port (probes + Service depend on it; `0` disables, local dev only). |
| `temporalWorker.resources` | `{}` | Worker resource requests/limits. |
| `migrations.enabled` | `true` | Goose `up` as a pre-install/pre-upgrade hook Job (idempotent by version tracking). |
| `service.type` / `service.port` | `ClusterIP` / `80` | Server Service. |
| `ingress.*` | disabled | Ingress for the MCP HTTP endpoint. |
| `metrics.serviceMonitor.enabled` / `interval` / `labels` | `false` / `30s` / `{}` | ServiceMonitor covering server **and** worker metrics endpoints. |
| `nodeSelector` / `tolerations` / `affinity` | `{}` / `[]` / `[]` | Scheduling. |

`values.schema.json` rejects unknown keys and any plaintext token/credential
field on purpose.

## Metrics

- Server: `/healthz` + `/readyz` on the MCP port; `/metrics` on `server.metricsPort`.
- Worker: `/metrics` + `/healthz` on `temporalWorker.metricsPort` (started
  after Temporal connect, so readiness is meaningful).
- Key worker counters: `strava_mcp_sync_runs_total`,
  `strava_mcp_activities_saved_total`, `strava_mcp_zone_sync_batches_total`,
  `strava_mcp_token_refresh_total`, `strava_mcp_secret_rotations_total`
  (`patched`/`error`), `strava_mcp_last_successful_sync_timestamp_seconds`.
  Temporal SDK metrics additionally report workflow/activity failure counts.

## Migration Job

`migrations.enabled` renders a pre-install/pre-upgrade Job running
`strava-mcp migrate up` (goose; idempotent by version tracking, safe to
re-run).