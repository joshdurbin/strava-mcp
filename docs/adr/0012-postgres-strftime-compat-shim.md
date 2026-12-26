# 0012. Keep SQLite-flavoured strftime queries behind a Postgres shim

Status: Accepted (2026-12-25)

## Context

The ported queries bucket by month and week using SQLite's `strftime('%Y-W%W', ...)`, whose week numbering is not ISO-8601 (weeks start Monday; days before the first Monday are week 00; calendar-year label).

## Decision

The first migration defines `strftime(format, timestamptz)` (and `strftime_week`) in Postgres with exact SQLite `%W` semantics (verified against SQLite for every day 1970–2100 before the SQLite engine was removed). Timestamps are normalized to UTC; unsupported formats raise instead of mis-rendering. Only `%Y-%m` and `%Y-W%W` are supported.

## Consequences

- (+) Weekly/monthly tool output stays consistent with the pre-migration behaviour.
- (-) Technical debt: nonstandard names in a Postgres codebase. A future change may replace them with `date_trunc`/ISO weeks plus an intentional tool-contract change; until then do not alter the shim's semantics.
