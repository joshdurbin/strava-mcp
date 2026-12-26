package db

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"
)

// TestMigrateAndSchemaCheck needs a reachable Postgres (STRAVA_MCP_TEST_DATABASE_URL,
// see `make test-postgres`). It runs inside a throwaway schema so it does not
// disturb other suites sharing the database.
func TestMigrateAndSchemaCheck(t *testing.T) {
	baseURL := os.Getenv("STRAVA_MCP_TEST_DATABASE_URL")
	if baseURL == "" {
		t.Skip("STRAVA_MCP_TEST_DATABASE_URL not set")
	}
	t.Chdir("../..") // migrationsDir is repo-relative

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	admin, err := Open(ctx, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	schema := fmt.Sprintf("dbtest_%d", time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")

	u, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	sqlDB, err := Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	// Open alone must not touch the schema: the check reports it as out of date.
	if err := EnsureSchemaCurrent(ctx, sqlDB); !errors.Is(err, ErrSchemaOutOfDate) {
		t.Fatalf("before migrate: err = %v, want ErrSchemaOutOfDate", err)
	}
	if err := Migrate(ctx, sqlDB); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := EnsureSchemaCurrent(ctx, sqlDB); err != nil {
		t.Fatalf("after migrate: %v", err)
	}
	// Re-running is a no-op (what a retried hook Job does).
	if err := Migrate(ctx, sqlDB); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}
