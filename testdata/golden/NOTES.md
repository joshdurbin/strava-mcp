# Golden MCP Tool Contract (Step 1 Baseline)

Captured **2026-12-23** from the SQLite-backed binary on branch
`postgres-temporal-migration` (baseline commit `45f36dd`), against a copy of
the real production SQLite DB.

## Files

| File | Purpose |
|---|---|
| `golden-contract.json` | `tools/list` schemas for all tools + `tools/call` sample outputs for each tool. The acceptance diff for the Postgres-backed server (PLAN.md §1.2, §7). |
| `dump_golden.py` | Reproduction script. Run it against the *old* binary + baseline DB to regenerate this exact file, or against the *new* Postgres-backed binary to produce the comparison dump. |

## Reproduction

```bash
python3 testdata/golden/dump_golden.py <binary> <baseline-db-copy> out.json
```

The script drives the server over stdio (`serve --port 0 --no-sync
--db-driver sqlite --db <copy>`): `initialize` → `notifications/initialized`
→ `tools/list` → one `tools/call` per tool with fixed arguments.
**CWD must be the repo root** — the server loads migrations from
`sql/migrations/` relative to the working directory.

## Corrections to PLAN.md

- The MCP server exposes **11 tools, not "20+"**: `analyze_progress`,
  `analyze_zones`, `check_training_load`, `compare_periods`,
  `count_activities`, `find_activities`, `get_activity_zones`,
  `get_metrics_summary`, `get_personal_records`, `get_training_summary`,
  `get_week_summary`. CLAUDE.md's "20+" claim is stale.
- Golden call args target `type: "Ride"` because the athlete has **no Run
  activities since 2019** (2025–2026: Ride 187, Walk 433, Workout 2). Empty
  Run results would make the sentinel diff vacuous.
- Baseline DB stats: 5,506 activities, 1,616 with zones; date range
  1999-08-22 (epoch-overflow artifact row — exclude from sentinel sums or
  handle explicitly) through 2026-04-18.

## Baseline quirks captured in the golden file (preserve-or-fix decisions needed)

These are *current* behaviors baked into `golden-contract.json`. When
comparing the Postgres-backed server, a diff here means either the new build
changed behavior (regression) or someone intentionally fixed a quirk — record
the decision in the commit.

1. **`count_activities` ignores the `type` filter.** With `type: "Ride"` it
   returns `count: 622` (all types in range) while the filter label claims
   `[type=Ride ...]`.
2. **`count_activities` `group_by: "month"` emits an empty `period` key** for
   the whole range instead of one row per month.
3. **`get_week_summary` accepts only `"current"` / `"last"`.** Any other value
   (e.g. ISO `"2026-W15"`) silently falls back to a relative last-7-days
   window (server.go, week parsing switch).
4. **Date-relative outputs:** `analyze_progress` (timeframe),
   `check_training_load` (recent weeks), and `get_week_summary` compute windows
   from `time.Now()`. Their golden text is pinned to capture date
   **2026-12-23**; when diffing old-vs-new builds, run both on the same day
   and/or normalize the `date_range` fields.
5. `get_personal_records` with a `type` filter but no `categories` returns
   5 records; with `categories: ["longest","fastest"]` it returns 1 — the
   category intersection behaves oddly but is preserved verbatim in the golden
   file only for the no-categories call.

## Determinism notes

- `db_sha256` in `_meta` fingerprints the baseline DB copy so a dump taken
  against a mutated DB is detectable.
- `find_activities` sorted output and all aggregates are byte-stable for a
  fixed DB and (for non-date-relative tools) fixed inputs.