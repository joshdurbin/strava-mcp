# 0009. Search stays in Postgres; no OpenSearch

Status: Accepted (2026-12-25)

## Context

We considered OpenSearch for activity search.

## Decision

Not adopted. One athlete has thousands of rows; all searches are structured filters, sorts, and aggregates that B-tree indexes and `GROUP BY` serve in milliseconds. OpenSearch would add a JVM service (1–2 GB) on a Pi cluster plus a second write path to keep consistent. If free-text over activity names is ever wanted, use `pg_trgm` (or a `tsvector` + GIN index) in Postgres.

## Consequences

- (+) One datastore, no sync drift.
- Revisit only for multi-athlete scale or GPS/geospatial search.
