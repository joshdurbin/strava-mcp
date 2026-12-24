.PHONY: build test test-cover test-postgres test-integration clean deps generate vet lint docker-build helm-lint helm-template

build:
	go build -o strava-mcp .

test:
	go test -timeout 30s ./...

test-cover:
	go test -timeout 30s -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

# Postgres-backed tests (auth storage, sync service). They skip unless
# STRAVA_MCP_TEST_DATABASE_URL is set, so plain `make test` and CI need no
# database. Requires a reachable Postgres; e.g.:
#   docker run -d --name strava-mcp-pgtest -e POSTGRES_PASSWORD=pgtest \
#     -e POSTGRES_DB=strava_mcp_test -p 55432:5432 postgres:16-alpine
#   make test-postgres
test-postgres:
	STRAVA_MCP_TEST_DATABASE_URL=$${STRAVA_MCP_TEST_DATABASE_URL:-postgres://postgres:pgtest@localhost:55432/strava_mcp_test?sslmode=disable} \
		go test -timeout 120s ./internal/auth/ ./internal/sync/ -v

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

lint: vet
	@echo "Running go vet... done"

docker-build:
	docker build -t strava-mcp:local .

helm-lint:
	helm lint charts/strava-mcp

helm-template:
	helm template strava-mcp charts/strava-mcp
