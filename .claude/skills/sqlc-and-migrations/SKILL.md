---
name: sqlc-and-migrations
description: Use when adding or changing a database table, column, index, or SQL query. Covers goose migrations, sqlc regeneration, Postgres placeholder quirks, and rollout-safe schema changes.
---

# Migrations and queries (goose + sqlc)

Read `docs/adr/0001`, `0005`, `0008` first.

## Steps
1. New migration in `sql/postgres/migrations/`, named `YYYYMMDDHHMM_description.sql`, with `-- +goose Up` / `-- +goose Down`. Wrap function bodies containing `;` in `-- +goose StatementBegin/End`.
2. Queries go in `sql/queries.sql` with `$N` placeholders and `-- name: X :one|:many|:exec`.
3. `make generate`, then `sqlc diff` must report nothing. Commit the regenerated `internal/db/*`.
4. If the MCP server uses the query, add it to the right small interface in `internal/server` (e.g. `AthleteQuerier`) rather than growing `Querier`; tests stub with an embedded interface.
5. `make test-postgres` (needs the `strava-mcp-pgtest` container or `STRAVA_MCP_TEST_DATABASE_URL`).

## Gotchas
- Optional filters: write `(col = $N OR $N IS NULL)` with the **typed comparison first**; Postgres rejects a bare `$N IS NULL` ("could not determine data type of parameter").
- Queries still call the `strftime(...)` shim defined in the first migration (ADR 0012); don't change its week semantics.
- **Rollout safety:** the migration Job runs before new pods roll, so the previous release's code runs against the new schema for a while. Additive changes only in one release (add nullable columns/tables); drop or rename in a later release. Migrations are forward-only.
- Only `migrate up` changes the schema. Never call `db.Migrate` from serve/worker paths.
- One-athlete invariants (e.g. `athlete_snapshot` `CHECK (singleton)`) belong in the schema.
