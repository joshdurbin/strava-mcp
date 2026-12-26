# 0011. The MCP server is read-only and serves synced data only

Status: Accepted (2026-12-25)

## Context

Other Strava MCP servers (community projects; we found no official one) call the Strava API live per tool call and expose raw endpoints (activities, segments, routes, clubs, gear). Ours exposes analytic tools over synced data.

## Decision

`serve` only queries Postgres. It never calls Strava, so Strava's rate limits are spent only by the Temporal worker and a flaky Strava API never breaks tool calls. Features that need Strava data (e.g. the athlete profile/totals) get a sync workflow and a table first, then a tool. We do not mirror raw-endpoint tools (segments, routes) because that would end the read-only property.

## Consequences

- (+) Fast, predictable tools; trivially scalable server; can run with a read-only DB role.
- (-) Data is as fresh as the last sync; some live-only Strava data is unavailable.
