.PHONY: build test test-race test-cover test-postgres test-integration clean deps generate vet lint docker-build helm-lint helm-template fmt-check sqlc-check check check-all pgtest-up pgtest-down

build:
	go build -o strava-mcp .

test:
	go test -timeout 30s ./...

# Same tests with the race detector (CI runs this).
test-race:
	go test -race -timeout 120s ./...

test-cover:
	go test -timeout 30s -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

# Postgres-backed tests (sync service, migrations). They skip unless
# STRAVA_MCP_TEST_DATABASE_URL is set, so plain `make test` and CI need no
# database. Requires a reachable Postgres; e.g.:
#   docker run -d --name strava-mcp-pgtest -e POSTGRES_PASSWORD=pgtest \
#     -e POSTGRES_DB=strava_mcp_test -p 55432:5432 postgres:16-alpine
#   make test-postgres
test-postgres:
	STRAVA_MCP_TEST_DATABASE_URL=$${STRAVA_MCP_TEST_DATABASE_URL:-postgres://postgres:pgtest@localhost:55432/strava_mcp_test?sslmode=disable} \
		go test -timeout 120s ./internal/sync/ ./internal/db/ -v

# Same database, plus the build-tagged sync integration suite.
test-integration:
	STRAVA_MCP_TEST_DATABASE_URL=$${STRAVA_MCP_TEST_DATABASE_URL:-postgres://postgres:pgtest@localhost:55432/strava_mcp_test?sslmode=disable} \
		go test -timeout 120s -tags integration ./internal/sync/ -v

clean:
	rm -f strava-mcp coverage.out

deps:
	go mod tidy

generate:
	sqlc generate

vet:
	go vet ./...

# workflowcheck flags non-determinism in Temporal workflow code (also run in CI).
lint: vet
	go run go.temporal.io/sdk/contrib/tools/workflowcheck@latest ./internal/temporal/...

docker-build:
	docker build -t strava-mcp:local .

# Lints the default render and the worker-enabled render (which requires athlete.id).
helm-lint:
	helm lint charts/strava-mcp
	helm lint charts/strava-mcp --set temporalWorker.enabled=true --set athlete.id=1
	helm template t charts/strava-mcp -f charts/strava-mcp/values-k3s.yaml --set athlete.id=1 --set postgres.databaseUrl=postgres://x >/dev/null
	helm template t charts/strava-mcp --set metrics.serviceMonitor.enabled=true --set temporalWorker.enabled=true --set athlete.id=1 >/dev/null
	@if helm template t charts/strava-mcp --set temporalWorker.enabled=true >/dev/null 2>&1; then echo "worker without athlete.id must fail"; exit 1; fi

helm-template:
	helm template strava-mcp charts/strava-mcp

fmt-check:
	@unformatted="$$(gofmt -l main.go internal)"; \
	if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi

# Fails if internal/db is stale relative to sql/ (run `make generate`).
sqlc-check:
	sqlc diff

# The one command to run before committing: formatting, vet + workflowcheck,
# unit tests, generated-code freshness, and chart lint. No database needed.
check: fmt-check lint test-race sqlc-check helm-lint

# check plus the Postgres-backed suites (starts the test container if needed).
check-all: check pgtest-up test-integration

# Throwaway Postgres for test-postgres / test-integration (matches their default URL).
pgtest-up:
	@docker start strava-mcp-pgtest >/dev/null 2>&1 || \
		docker run -d --name strava-mcp-pgtest -e POSTGRES_PASSWORD=pgtest \
			-e POSTGRES_DB=strava_mcp_test -p 55432:5432 postgres:16-alpine >/dev/null
	@until docker exec strava-mcp-pgtest pg_isready -U postgres -d strava_mcp_test >/dev/null 2>&1; do sleep 1; done
	@echo "pgtest ready: postgres://postgres:pgtest@localhost:55432/strava_mcp_test?sslmode=disable"

pgtest-down:
	-docker rm -f strava-mcp-pgtest
