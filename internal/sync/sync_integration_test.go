//go:build integration

package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/strava"
	"github.com/pressly/goose/v3"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// openTestDB opens the Postgres test database, applies migrations, and
// truncates activities so each run starts clean. Skipped unless
// STRAVA_MCP_TEST_DATABASE_URL is set (see `make test-postgres`).
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()

	url := os.Getenv("STRAVA_MCP_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("STRAVA_MCP_TEST_DATABASE_URL not set; skipping Postgres-backed integration test (see make test-postgres)")
	}

	ctx := context.Background()
	sqlDB, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("failed to open test database: %v", err)
	}

	// Tests run with the working directory at the package, so the migration
	// tree is reached relatively (repo root = ../..).
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS(filepath.Join("..", "..", "sql", "postgres", "migrations")))
	if err != nil {
		sqlDB.Close()
		t.Fatalf("failed to create migration provider: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		sqlDB.Close()
		t.Fatalf("failed to apply migrations: %v", err)
	}

	if _, err := sqlDB.ExecContext(ctx, "TRUNCATE activities RESTART IDENTITY CASCADE"); err != nil {
		sqlDB.Close()
		t.Fatalf("failed to reset activities: %v", err)
	}

	return sqlDB
}

func TestSyncIntegration(t *testing.T) {
	// Create test activities that the mock server will return
	testActivities := []strava.Activity{
		{
			ID:                 1,
			Name:               "Morning Run",
			Distance:           5000,
			MovingTime:         1800,
			ElapsedTime:        2000,
			TotalElevationGain: 50,
			Type:               "Run",
			SportType:          "Run",
			StartDate:          time.Date(2024, 1, 15, 8, 0, 0, 0, time.UTC),
			StartDateLocal:     time.Date(2024, 1, 15, 9, 0, 0, 0, time.UTC),
			Timezone:           "(GMT+01:00) Europe/Paris",
			AverageSpeed:       2.78,
			MaxSpeed:           4.5,
			AverageHeartrate:   145,
			MaxHeartrate:       175,
			Kilojoules:         350,
		},
		{
			ID:                 2,
			Name:               "Evening Ride",
			Distance:           25000,
			MovingTime:         3600,
			ElapsedTime:        4000,
			TotalElevationGain: 200,
			Type:               "Ride",
			SportType:          "Ride",
			StartDate:          time.Date(2024, 1, 14, 17, 0, 0, 0, time.UTC),
			StartDateLocal:     time.Date(2024, 1, 14, 18, 0, 0, 0, time.UTC),
			Timezone:           "(GMT+01:00) Europe/Paris",
			AverageSpeed:       6.94,
			MaxSpeed:           12.0,
			Kilojoules:         800,
		},
	}

	// Create mock Strava API server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if page == "1" {
			json.NewEncoder(w).Encode(testActivities)
		} else {
			json.NewEncoder(w).Encode([]strava.Activity{})
		}
	}))
	defer server.Close()

	// Open the Postgres test database (skipped without the env var).
	sqlDB := openTestDB(t)
	defer sqlDB.Close()

	// Create queries and client
	queries := db.New(sqlDB)
	client := strava.NewClientWithBaseURL("test-token", server.URL)

	// Fetch pages the way the Temporal activity does and save each one.
	ctx := context.Background()
	var saved int
	for page := 1; ; page++ {
		activities, _, err := client.FetchActivitiesPage(ctx, page, 0)
		if err != nil {
			t.Fatalf("fetching page %d: %v", page, err)
		}
		if len(activities) == 0 {
			break
		}
		for _, a := range activities {
			if err := queries.CreateActivity(ctx, ConvertActivityToParams(a)); err != nil {
				t.Fatalf("saving activity %d: %v", a.ID, err)
			}
			saved++
		}
	}
	if saved != 2 {
		t.Errorf("expected 2 saved activities, got %d", saved)
	}

	// Verify activities in database
	count, err := queries.CountActivities(ctx)
	if err != nil {
		t.Fatalf("failed to count activities: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 activities in database, got %d", count)
	}

	// Verify specific activity
	activity, err := queries.GetActivity(ctx, 1)
	if err != nil {
		t.Fatalf("failed to get activity: %v", err)
	}
	if activity.Name != "Morning Run" {
		t.Errorf("expected activity name 'Morning Run', got '%s'", activity.Name)
	}
}
