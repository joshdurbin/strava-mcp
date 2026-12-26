# 0007. Prometheus-only metrics; Temporal SDK metrics via a small adapter

Status: Accepted (2026-12-25)

## Context

We want metrics from the server and worker. Options: OpenTelemetry, or Prometheus (the cluster already uses ServiceMonitors).

## Decision

Prometheus only (`/metrics`, one ServiceMonitor for server and worker). The Temporal SDK's metrics are exported through a small adapter (`internal/observability/temporal_metrics.go`) that implements `client.MetricsHandler` on `client_golang`, rather than adding the `tally` contrib dependency tree or OpenTelemetry. A second label set for an existing SDK metric name is exported with a `_vN` suffix instead of failing registration.

## Consequences

- (+) Few dependencies, matches the cluster's tooling.
- (-) No OTLP/tracing; adopt OpenTelemetry later if traces are wanted (the adapter is the only SDK coupling).
