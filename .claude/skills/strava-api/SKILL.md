---
name: strava-api
description: Use when adding or changing anything that calls the Strava API or reasons about its limits, scopes, tokens, or data: internal/strava, internal/auth, sync activities, rate-limit handling.
---

# Strava API facts for this repo

Official docs: https://developers.strava.com/docs/ (reference) and /docs/rate-limits/. Verify there before relying on anything below that is not in the code.

## What we call (all single-athlete, read-only)
| Endpoint | Used for | Cost |
|---|---|---|
| `GET /athlete/activities?page&per_page=200&after=<epoch>` | delta/full activity sync | 1 request per page |
| `GET /activities/{id}/zones` | zone sync | **1 request per activity** (Summit only) |
| `GET /athlete` | `VerifyAthlete`, profile, gear (`bikes`/`shoes`) | 1 |
| `GET /athletes/{id}/stats` | totals snapshot | 1 |
| `GET /athlete/zones` | athlete zone settings (`profile:read_all`; 401/403 stores "not available") | 1 |
| `POST /oauth/token` | token refresh | not verified whether it counts toward the read budget; treat as 1 |

## Limits (`internal/strava/client.go`)
- Read limits: 100 requests / 15 min (windows reset at :00/:15/:30/:45) and 1000 / day (midnight UTC). Headers on **every** response: `X-RateLimit-Limit` and `X-RateLimit-Usage`, each `"15min,daily"`. `parseRateLimitHeaders` reads them; activities keep a snapshot and defer *before* spending the last requests.
- 429 = `ErrRateLimited`. It is a typed deferral to the workflow, never an activity error (ADR 0003). Daily exhaustion stops the day's work; 15-min exhaustion sleeps to the next window.
- Zone backfill is the budget hog: one request per activity, so thousands of activities take days. Never add per-activity calls (e.g. detailed activity, streams) without costing them against the 1000/day budget and deferring.

## Auth
- Scopes requested: `activity:read_all` (private activities) and `profile:read_all` (athlete zone settings for `get_athlete_zones`), as one comma-delimited parameter. Changing scopes means re-running `auth bootstrap`; a token without `profile:read_all` still works, zones are just stored as "not available".
- Access tokens last ~6 hours. **Refresh tokens rotate**: every refresh returns a new refresh token, and using a consumed one invalidates the pair. Hence one rotator only (advisory lock), save the new set to the Secret immediately after refreshing, and never "retry" a refresh blindly (ADR 0013).
- Client ID/secret and the three token values live only in the pre-created auth Secret (never in Postgres, ADR 0013). The worker reads them through the Kubernetes API and writes rotated tokens back with a generation test-and-set; `data` values are base64 on the wire.

## Response quirks
- 402 on zones = no Strava Summit: `ErrPremiumRequired`, sticky for the worker's life; the workflow stops zone sync (non-retryable semantics).
- 404 on zones = activity has none (not an error).
- Other 4xx (401/403 etc.) are permanent for these credentials: `StravaClientError`, non-retryable. 5xx and network errors retry under the activity policy.
- Activities can be edited or uploaded late: delta sync re-reads a 48h overlap (`deltaOverlapWindow`); writes must stay idempotent upserts.
- Every activity payload carries `athlete.id`; reject mismatches (ADR 0006).

## Testing
Use `httptest` servers with `strava.NewClientWithBaseURL`; set rate-limit headers explicitly to exercise 15-min vs daily deferrals. Never call the real API in tests.
