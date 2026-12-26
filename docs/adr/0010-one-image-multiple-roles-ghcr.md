# 0010. One multi-arch image, role chosen by subcommand, published to GHCR

Status: Accepted (2026-12-25)

## Context

Server, worker, migration, and bootstrap share all code; the cluster has arm64 (Raspberry Pi) nodes.

## Decision

One distroless, non-root, `CGO_ENABLED=0` image whose entrypoint subcommand selects the role (`serve`, `temporal worker`, `migrate up`, `auth bootstrap`). GitHub Actions builds linux/amd64 + linux/arm64 with buildx/QEMU and pushes to `ghcr.io/<owner>/strava-mcp` using the built-in `GITHUB_TOKEN` on `main` and `v*` tags (PRs build amd64 only, no push). Tags: branch, git tag, `sha-<short>`. Deployments pin an immutable tag (default pull policy `IfNotPresent`). Private packages need an `imagePullSecrets` entry, applied to every pod spec including the migration Job.

## Consequences

- (+) Free for public repos; one artifact to version and roll back.
- (-) QEMU arm64 builds are slow; native arm64 runners would speed them up.
