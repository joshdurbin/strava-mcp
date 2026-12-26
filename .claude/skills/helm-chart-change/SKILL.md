---
name: helm-chart-change
description: Use when editing anything under charts/strava-mcp: templates, values, schema, hooks, or the Dockerfile/Docker workflow that the chart deploys.
---

# Changing the Helm chart

Read `docs/adr/0004`, `0005`, `0010`, `0013` and `charts/strava-mcp/README.md` first.

## Rules
- **Secrets policy:** the chart never renders Strava credentials or tokens; they live in the pre-created auth Secret (`auth.existingSecret`). `values.schema.json` has `additionalProperties: false` and rejects plaintext token fields — keep it that way. The auth Secret is never mounted: the worker reads and rotates it through the Kubernetes API (ADR 0013; the Role is rendered whenever the worker is enabled). Only the DB URL is a read-only projected file at `/run/secrets`; never env vars or flags for secrets.
- **Hook ordering:** the migration Job is `pre-install,pre-upgrade` (weight 0). Anything it needs on a fresh install (the chart-rendered DB Secret) must be a hook with a lower weight (-10); hook resources are not deleted by `helm uninstall`. The Job and serve mount no ServiceAccount token; only the worker uses the chart ServiceAccount (bound to the auth-Secret Role). Do not make the ServiceAccount a hook: recreating it on upgrade invalidates the worker's bound token. Render with `metrics.serviceMonitor.enabled=true` and the k3s profile when touching templates (`make helm-lint`).
- New values: add to `values.yaml`, `values.schema.json` (types/required), the chart README table, and `values-k3s.yaml` if the Pi profile differs. Required config uses `{{ if not ... }}{{ fail "..." }}{{ end }}` (Helm's `required` accepts `0`).
- Every pod spec (serve, worker, migration Job) gets `imagePullSecrets`.
- Pin image tags (`sha-<short>`/`vX.Y.Z`); `IfNotPresent` won't re-pull moving tags.

## Verify
```sh
helm lint charts/strava-mcp --set athlete.id=1
helm template x charts/strava-mcp -f charts/strava-mcp/values-k3s.yaml --set athlete.id=1
helm template x charts/strava-mcp --set temporalWorker.enabled=true   # must FAIL: athlete.id required
```
