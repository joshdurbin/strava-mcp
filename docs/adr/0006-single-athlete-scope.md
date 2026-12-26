# 0006. The deployment syncs exactly one athlete

Status: Accepted (2026-12-25)

## Context

This is a personal tool. Multi-athlete support would complicate auth, schema, rate limiting (Strava limits are per application), and every query.

## Decision

The athlete is configuration (`--athlete-id`, `STRAVA_MCP_ATHLETE_ID`, chart `athlete.id`; the worker refuses to start without it). The `VerifyAthlete` activity (cached per access token) runs first in the sync workflows and fails non-retryably (`StravaAthleteMismatch`) if the credentials belong to someone else; activities carrying another athlete's ID are rejected. Athlete profile and Strava-computed totals live in a one-row `athlete_snapshot` table (`CHECK (singleton)`), synced every 6 hours and served by `get_athlete_profile`. Tools take no athlete parameter.

## Consequences

- (+) Simple queries and schema; wrong credentials cannot pollute the database.
- (-) Supporting a second athlete means a schema change and per-athlete auth, not a flag.
