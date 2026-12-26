---
name: mcp-tool-change
description: Use when adding or changing an MCP tool, resource, or prompt in internal/server. Covers description conventions, read-only constraints, registration, and tests.
---

# Changing MCP tools

Read `docs/adr/0006`, `0011` first. Tools live in `internal/server/*.go`.

## Conventions
- The server is **read-only and stateless**: tools query Postgres only, never call Strava. Data a tool needs must be synced by a Temporal workflow into a table first.
- Register with `mcp.AddTool` in a `registerXTools()` called from `New`, with `ReadOnlyHint`, `IdempotentHint`, `OpenWorldHint=false`, `DestructiveHint=false` annotations.
- Descriptions follow the existing shape: summary, "Use when:", "Parameters:", "Returns:", an example. They are the model-facing UI; keep them concrete.
- Return structured output with insights/suggested follow-ups where the existing tools do. Empty-data cases return a message, not an error.
- Tools are single-athlete: no athlete parameter.
- Update the tool count in the `New` log line, README tool table, and CLAUDE.md if it is mentioned.

## Tests
Stub only what the handler uses (embed `Querier` in a small struct, as in `athlete_test.go`; older tests use full hand-written mocks) and call the handler directly. Handlers use `s.queries` (the `Querier` interface); only add a separate small interface for methods not in `Querier`, and never type-assert without the `, ok` check. Update the count in `registration_test.go` when adding a tool. Cover: data present, no rows, query error.
