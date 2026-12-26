# 0001. Postgres (CloudNativePG) replaces SQLite; no data port

Status: Accepted (2026-12-25)

## Context

The project began as a single-user CLI with a local SQLite file, synced by in-process ticker workers. It now runs on Kubernetes (k3s on arm64) as separate server and worker pods that need a shared, networked store.

## Decision

Postgres is the only supported engine, run in-cluster by CloudNativePG. We **start over** instead of porting data: the new stack re-syncs everything from Strava. The activity list is cheap (200 per request, so roughly 30 requests for about 5.5k activities); zone data costs one request per activity and spreads across several days under the 1,000-per-day budget. The SQLite importer, dual-driver store, and sentinel comparison harness were built, proved, and then deleted.

## Consequences

- (+) One shared store; server stays stateless and horizontally scalable; real DDL/constraints.
- (-) No in-place downgrade to the SQLite era; rollback means the old binary on its old snapshot (stale by the downtime).
- (-) A full re-sync spends API quota (zones take days to backfill); zone data needs Strava Summit.
