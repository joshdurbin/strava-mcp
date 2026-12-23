.PHONY: build test test-cover test-postgres test-sentinel clean deps generate vet lint docker-build helm-lint helm-template

build:
	go build -o strava-mcp .

test:
	go test -timeout 30s ./...

test-cover:
	go test -timeout 30s -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

# Postgres-gated verification (week-shim sentinel tests, PLAN.md §2.1/§2.3).
# Requires a reachable Postgres; e.g.:
#   docker run -d --name strava-mcp-pgtest -e POSTGRES_PASSWORD=pgtest \
#     -e POSTGRES_DB=strava_mcp_test -p 55432:5432 postgres:16-alpine
#   make test-postgres
test-postgres:
	STRAVA_MCP_TEST_DATABASE_URL=$${STRAVA_MCP_TEST_DATABASE_URL:-postgres://postgres:pgtest@localhost:55432/strava_mcp_test?sslmode=disable} \
		go test -timeout 120s -run TestWeekShim ./internal/store/ -v

# Query sentinel comparison (PLAN.md §2.3): runs EVERY read query from
# sql/queries.sql against a baseline SQLite snapshot and against Postgres
# holding the same imported data, then diffs results row-for-row. The
# snapshot is copied before any mutation; the original is never touched.
#
# Usage:
#   make test-sentinel STRAVA_MCP_SENTINEL_SQLITE=/path/to/baseline.db
#
# STRAVA_MCP_TEST_DATABASE_URL defaults to the local pgtest container.
test-sentinel:
	@test -n "$(STRAVA_MCP_SENTINEL_SQLITE)" || { echo "usage: make test-sentinel STRAVA_MCP_SENTINEL_SQLITE=/path/to/baseline.db"; exit 1; }
	STRAVA_MCP_TEST_DATABASE_URL=$${STRAVA_MCP_TEST_DATABASE_URL:-postgres://postgres:pgtest@localhost:55432/strava_mcp_test?sslmode=disable} \
	STRAVA_MCP_SENTINEL_SQLITE=$(STRAVA_MCP_SENTINEL_SQLITE) \
		go test -timeout 300s -run TestQuerySentinel ./internal/cmd/ -v

clean:
	rm -f strava-mcp coverage.out

deps:
	go mod tidy

generate:
	sqlc generate

vet:
	go vet ./...

lint: vet
	@echo "Running go vet... done"

docker-build:
	docker build -t strava-mcp:local .

helm-lint:
	helm lint charts/strava-mcp

helm-template:
	helm template strava-mcp charts/strava-mcp
