# 13. Strava credentials live only in the Kubernetes Secret, read through the API

Status: Accepted (2026-12-25). Supersedes parts of [0004](0004-secrets-and-token-rotation.md).

## Context

The first design inherited an `auth_config` table from the SQLite era and made Postgres the canonical store for the client secret and tokens, with the worker copying the projected Secret's contents into it on every start and patching the Secret afterwards. That put plaintext credentials in a second place (the database and its backups), contradicted the rule that credentials never leave the pre-created Secret, and could lose a rotation: a crash between the DB write and the Secret patch followed by a restart overwrote the DB with the stale, already-consumed refresh token. Projected files also lag the API by up to minutes, which forced a 150-second polling wait after every rotation.

## Decision

- The Kubernetes auth Secret is the **only** store of the client ID/secret and the rotating token set; locally a directory of one-file-per-key files plays that role (`DirStore`). The `auth_config` table and its queries are dropped.
- The worker reads the Secret through the Kubernetes API (`KubeStore`, `get`) and writes rotated tokens with a JSON Patch (`patch`) that tests the `strava-mcp/token-generation` annotation (compare-and-swap). Secret `data` values are base64-encoded. RBAC is a Role on that one Secret (`resourceNames`), rendered whenever the worker is enabled. The Secret is not mounted into any pod; `serve` and the migration Job never see Strava credentials.
- One rotator at a time: a Postgres advisory lock (a mutex only, no secret data) is held while the Manager reloads the Secret, refreshes with Strava, and saves the new set. Waiters poll the Secret until the rotator's result appears.
- `auth bootstrap` writes to exactly one destination (`--kube-secret` via kubectl, or `--out-dir`) and never touches the database. It resets the generation annotation so a concurrent rotator cannot overwrite fresh tokens.
- A Strava 4xx on refresh is a non-retryable error (re-bootstrap needed). A failed save after a successful refresh is logged at error level and counted (`strava_mcp_secret_rotations_total{status="error"}`).

## Consequences

- (+) One copy of the credentials; no plaintext secrets in Postgres or its backups; no startup overwrite of newer tokens with older ones; no projection lag or polling machinery; `serve` is credential-free.
- (+) The rotation code is smaller and testable with a fake Secret API that enforces base64 and JSON Patch semantics (the previous tests used a permissive fake and missed that raw, non-base64 values were being patched).
- (-) The worker depends on the Kubernetes API at runtime (already true for rotation) and has `get` on the auth Secret.
- (-) The window between a successful Strava refresh and a successful Secret write is still unprotected (the same window existed with the DB write): the new refresh token exists only in memory. We keep it short (no projection wait), retry the save on conflicts, and make failure loud.
- Migrations: a new migration drops `auth_config`; nothing was deployed with it, so there is no rollout-compatibility concern.
