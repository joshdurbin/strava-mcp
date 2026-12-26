# 0004. Secrets are pre-created and projected; tokens rotate via JSON Patch under an advisory lock

Status: Superseded in part by [0013](0013-credentials-only-in-kubernetes-secret.md) (2026-12-25). The pre-created Secret, JSON-Patch test-and-set, advisory lock, and RBAC scoping still stand; "the DB is canonical", projected credential files, and the projection wait were replaced.

## Context

Strava rotates refresh tokens: using a consumed refresh token invalidates the pair. Rendering tokens from Helm values would let GitOps clobber rotated tokens. Env vars leak into process listings and logs.

## Decision

- The Strava credentials/token Secret (`strava-mcp-auth`) is created out of band and never rendered from values (the schema rejects plaintext token fields). The DB URL may be chart-rendered or an `existingSecret`.
- Workloads read secrets as read-only projected files under `/run/secrets` (env fallback for local development); never flags, never logged.
- Exactly one rotator: the token-refresh activity holds a Postgres advisory lock while refreshing and writing the DB (canonical). After releasing it, the worker JSON-Patches the auth Secret with a test predicate on a generation annotation and polls the projected file (5s poll, 150s budget) until the kubelet catches up. Conflicts and slow projections are typed pending results; the workflow re-runs the idempotent activity up to 10 times, then fails visibly.
- The worker ServiceAccount has `get`+`patch` on that one Secret (resourceNames-scoped). A ~270-line in-cluster REST client (`internal/kube`) is used instead of client-go.

## Consequences

- (+) No secret material in Git, args, or logs; no double-rotation; crash between DB write and Secret patch heals on the next tick.
- (-) Projected-file lag makes rotation take up to minutes; we own a small Kubernetes client (revisit client-go if needs grow: watch, auth refresh).
