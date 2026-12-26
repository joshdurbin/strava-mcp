---
name: observability-change
description: Use when adding, renaming, or removing Prometheus metrics, health endpoints, ServiceMonitor settings, or the Temporal SDK metrics adapter.
---

# Changing metrics and health endpoints

Read `docs/adr/0007` first. Prometheus only; no OpenTelemetry.

## Where things live
- App metrics: `internal/observability/metrics.go` (`promauto`, default registry), all named `strava_mcp_*`. Counters end `_total`, durations are histograms in `_seconds`, timestamps `_timestamp_seconds`.
- Temporal SDK metrics: `internal/observability/temporal_metrics.go` adapts `client.MetricsHandler` to Prometheus; only the **worker** attaches it (`TemporalWorker`). Same-name metrics with a different label set are exported as `<name>_v2`, `_v3`, ... rather than failing registration.
- Endpoints: server serves `/healthz` and `/readyz` on the MCP port and `/metrics` on `server.metricsPort` (or the MCP port when 0); worker serves `/metrics` + `/healthz` via `startMetricsServer`, started only **after** auth and the Temporal connection succeed, so readiness is meaningful.
- Chart: one ServiceMonitor selects the shared selector labels and scrapes the `metrics` port of both the server and worker Services.

## Rules
- **Label cardinality:** labels are small closed sets (`kind`, `status`, `method`, normalized `path`). Never label with activity IDs, tokens, URLs, error strings, or free text.
- **Workflows cannot touch metrics** (determinism). Emit from activities; `RecordSyncRun` is the pattern for workflow-level outcomes.
- Record failures and outcomes, not just successes: counters take a `status` label (`success|error|patched`; sync runs also use `premium_required`).
- Never expose secrets or tokens in metric labels, help text, or logs.
- Renaming a metric breaks dashboards and alerts: add the new name, keep the old for a release, note it in the README Metrics section.

## Verify
- A unit test using a fresh `prometheus.NewRegistry()` (see `temporal_metrics_test.go`) — never assert against the global registry.
- Locally: run the worker/server with `--metrics-port 9090` and `curl localhost:9090/metrics | grep strava_mcp_`.
- Update the README Metrics section and the chart README Metrics section.
