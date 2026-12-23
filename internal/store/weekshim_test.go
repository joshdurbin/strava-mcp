package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Tests for the SQLite strftime() compatibility shim installed by
// sql/postgres/migrations/202602201439_initial_schema.sql (PLAN.md §2.1/§2.3).
//
// The shim must reproduce SQLite's '%Y-W%W' week bucketing exactly:
// 00-based, Monday-first weeks, days before the year's first Monday are week
// 00, and the label year is the calendar year (NOT ISO-8601 week numbering).
//
// Two layers of verification:
//
//  1. Always-on: golden fixtures + a full 1970-2100 day sweep computed with
//     modernc.org/sqlite (test-only dependency, per PLAN.md §2.3) and compared
//     against the Go mirror of the SQL formula (sqliteWeekLabel). This proves
//     the formula and the fixtures against real SQLite.
//  2. Gated: TestWeekShimPostgres runs the same sweep plus fixture checks
//     against a real Postgres (goose-applied migration) when
//     STRAVA_MCP_TEST_DATABASE_URL is set:
//
//     STRAVA_MCP_TEST_DATABASE_URL=postgres://user:pass@host:5432/db \
//       go test -run TestWeekShimPostgres ./internal/store/
//
//     (or: make test-postgres). Skipped when the variable is unset.

// weekFixture holds a date and the SQLite ground truth for it, generated with
// SQLite 3.54 via: SELECT strftime('%Y-W%W', d), strftime('%Y-%m', d).
type weekFixture struct {
	date    string // YYYY-MM-DD
	week    string // SQLite '%Y-W%W'
	month   string // SQLite '%Y-%m'
	weekNum int    // strftime_week() integer value for the same instant
}

// weekFixtures concentrates on year-boundary and leap-day edges (PLAN.md
// §2.3): 2023-12-31, 2024-01-01, the 2024-12-29..2025-01-05 leap-year /
// week-numbering edge, plus mid-year sanity dates.
var weekFixtures = []weekFixture{
	{"2023-12-24", "2023-W51", "2023-12", 51},
	{"2023-12-25", "2023-W52", "2023-12", 52},
	{"2023-12-26", "2023-W52", "2023-12", 52},
	{"2023-12-27", "2023-W52", "2023-12", 52},
	{"2023-12-28", "2023-W52", "2023-12", 52},
	{"2023-12-29", "2023-W52", "2023-12", 52},
	{"2023-12-30", "2023-W52", "2023-12", 52},
	{"2023-12-31", "2023-W52", "2023-12", 52},
	{"2024-01-01", "2024-W01", "2024-01", 1},
	{"2024-01-02", "2024-W01", "2024-01", 1},
	{"2024-01-03", "2024-W01", "2024-01", 1},
	{"2024-01-04", "2024-W01", "2024-01", 1},
	{"2024-01-05", "2024-W01", "2024-01", 1},
	{"2024-01-06", "2024-W01", "2024-01", 1},
	{"2024-01-07", "2024-W01", "2024-01", 1},
	{"2024-01-08", "2024-W02", "2024-01", 2},
	{"2024-02-28", "2024-W09", "2024-02", 9},
	{"2024-02-29", "2024-W09", "2024-02", 9},
	{"2024-07-04", "2024-W27", "2024-07", 27},
	{"2024-12-28", "2024-W52", "2024-12", 52},
	{"2024-12-29", "2024-W52", "2024-12", 52},
	{"2024-12-30", "2024-W53", "2024-12", 53}, // ISO would call this 2025-W01
	{"2024-12-31", "2024-W53", "2024-12", 53}, // ISO would call this 2025-W01
	{"2025-01-01", "2025-W00", "2025-01", 0},  // week 00: before first Monday
	{"2025-01-02", "2025-W00", "2025-01", 0},
	{"2025-01-03", "2025-W00", "2025-01", 0},
	{"2025-01-04", "2025-W00", "2025-01", 0},
	{"2025-01-05", "2025-W00", "2025-01", 0},
	{"2025-01-06", "2025-W01", "2025-01", 1}, // first Monday of 2025
	{"2025-12-28", "2025-W51", "2025-12", 51},
	{"2025-12-29", "2025-W52", "2025-12", 52},
	{"2025-12-30", "2025-W52", "2025-12", 52},
	{"2025-12-31", "2025-W52", "2025-12", 52},
	{"2026-01-01", "2026-W00", "2026-01", 0},
	{"2026-01-02", "2026-W00", "2026-01", 0},
	{"2026-01-03", "2026-W00", "2026-01", 0},
	{"2026-01-04", "2026-W00", "2026-01", 0},
	{"2026-01-05", "2026-W01", "2026-01", 1}, // first Monday of 2026
	{"2000-02-29", "2000-W09", "2000-02", 9},
	{"2100-02-28", "2100-W08", "2100-02", 8},
}

// sqliteWeekLabel is the Go mirror of the strftime() shim's '%Y-W%W' branch
// in sql/postgres/migrations/202602201439_initial_schema.sql:
//
//	offset = days from Jan 1 to the first Monday of the year
//	       = (8 - isodow(Jan 1)) % 7        (isodow: Mon=1 .. Sun=7)
//	%W     = (dayOfYear - offset + 6) / 7   (integer division)
func sqliteWeekLabel(t time.Time) string {
	jan1 := time.Date(t.Year(), time.January, 1, 0, 0, 0, 0, time.UTC)
	// Go Weekday: Sunday=0 .. Saturday=6; isodow: Monday=1 .. Sunday=7.
	isodow := int(jan1.Weekday())
	if isodow == 0 {
		isodow = 7
	}
	offset := (8 - isodow) % 7
	week := (t.YearDay() - offset + 6) / 7
	return fmt.Sprintf("%d-W%02d", t.Year(), week)
}

func utcDate(date string) time.Time {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		panic(err)
	}
	return t
}

// TestWeekShimSQLiteGoldenValues validates the golden fixtures themselves
// against real SQLite (modernc), so the fixtures used to check the Postgres
// shim are provably SQLite ground truth.
func TestWeekShimSQLiteGoldenValues(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	for _, fx := range weekFixtures {
		t.Run(fx.date, func(t *testing.T) {
			var week, month string
			err := db.QueryRowContext(ctx,
				`SELECT strftime('%Y-W%W', ?), strftime('%Y-%m', ?)`, fx.date, fx.date,
			).Scan(&week, &month)
			if err != nil {
				t.Fatalf("strftime(%s): %v", fx.date, err)
			}
			if week != fx.week {
				t.Errorf("sqlite week for %s = %q, golden = %q", fx.date, week, fx.week)
			}
			if month != fx.month {
				t.Errorf("sqlite month for %s = %q, golden = %q", fx.date, month, fx.month)
			}
			if got := sqliteWeekLabel(utcDate(fx.date)); got != fx.week {
				t.Errorf("Go formula for %s = %q, sqlite = %q", fx.date, got, fx.week)
			}
		})
	}
}

// TestWeekShimFormulaMatchesSQLite sweeps every day from 1970-01-01 through
// 2100-12-31 and asserts the Go mirror of the SQL formula agrees with SQLite
// on both '%Y-W%W' and '%Y-%m'.
func TestWeekShimFormulaMatchesSQLite(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	defer db.Close()

	rows, err := db.Query(`
		WITH RECURSIVE days(d) AS (
			SELECT date('1970-01-01')
			UNION ALL
			SELECT date(d, '+1 day') FROM days WHERE d < '2100-12-31'
		)
		SELECT d, strftime('%Y-W%W', d), strftime('%Y-%m', d) FROM days
	`)
	if err != nil {
		t.Fatalf("sweep query: %v", err)
	}
	defer rows.Close()

	checked := 0
	mismatches := 0
	for rows.Next() {
		var date, week, month string
		if err := rows.Scan(&date, &week, &month); err != nil {
			t.Fatalf("scanning row: %v", err)
		}
		tm := utcDate(date)
		if got := sqliteWeekLabel(tm); got != week {
			mismatches++
			if mismatches <= 10 {
				t.Errorf("week mismatch for %s: formula = %q, sqlite = %q", date, got, week)
			}
		}
		if got := tm.Format("2006-01"); got != month {
			mismatches++
			if mismatches <= 10 {
				t.Errorf("month mismatch for %s: formula = %q, sqlite = %q", date, got, month)
			}
		}
		checked++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("sweep rows: %v", err)
	}
	if checked < 47000 {
		t.Fatalf("sweep only covered %d days, expected ~47847", checked)
	}
	if mismatches > 0 {
		t.Fatalf("%d mismatches out of %d days", mismatches, checked)
	}
}

// TestWeekShimPostgres runs the fixtures and the full sweep against a real
// Postgres with the goose migration applied. Skipped unless
// STRAVA_MCP_TEST_DATABASE_URL is set.
func TestWeekShimPostgres(t *testing.T) {
	url := os.Getenv("STRAVA_MCP_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("STRAVA_MCP_TEST_DATABASE_URL not set; skipping Postgres week-shim verification")
	}

	ctx := context.Background()
	sqlDB, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("opening postgres: %v", err)
	}
	defer sqlDB.Close()
	if err := sqlDB.PingContext(ctx); err != nil {
		t.Fatalf("pinging postgres: %v", err)
	}

	// Apply the migration under test (same FS the binary uses from WORKDIR /).
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS("../../sql/postgres/migrations"))
	if err != nil {
		t.Fatalf("creating migration provider: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("applying migrations: %v", err)
	}

	t.Run("GoldenFixtures", func(t *testing.T) {
		for _, fx := range weekFixtures {
			t.Run(fx.date, func(t *testing.T) {
				var week, month string
				var weekNum int
				err := sqlDB.QueryRowContext(ctx,
					`SELECT strftime('%Y-W%W', $1::timestamptz),
					        strftime('%Y-%m', $1::timestamptz),
					        strftime_week($1::timestamptz)`,
					fx.date+" 00:00:00+00",
				).Scan(&week, &month, &weekNum)
				if err != nil {
					t.Fatalf("strftime(%s): %v", fx.date, err)
				}
				if week != fx.week {
					t.Errorf("postgres week for %s = %q, sqlite golden = %q", fx.date, week, fx.week)
				}
				if month != fx.month {
					t.Errorf("postgres month for %s = %q, sqlite golden = %q", fx.date, month, fx.month)
				}
				if weekNum != fx.weekNum {
					t.Errorf("strftime_week(%s) = %d, sqlite golden = %d", fx.date, weekNum, fx.weekNum)
				}
			})
		}
	})

	t.Run("FullSweep1970to2100", func(t *testing.T) {
		rows, err := sqlDB.QueryContext(ctx, `
			SELECT day::date, strftime('%Y-W%W', day), strftime('%Y-%m', day)
			FROM generate_series('1970-01-01'::date, '2100-12-31'::date, '1 day') AS day
			ORDER BY day
		`)
		if err != nil {
			t.Fatalf("sweep query: %v", err)
		}
		defer rows.Close()

		checked, mismatches := 0, 0
		for rows.Next() {
			var day time.Time
			var week, month string
			if err := rows.Scan(&day, &week, &month); err != nil {
				t.Fatalf("scanning row: %v", err)
			}
			tm := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
			if got := sqliteWeekLabel(tm); got != week {
				mismatches++
				if mismatches <= 10 {
					t.Errorf("week mismatch for %s: postgres = %q, sqlite-derived = %q", day.Format("2006-01-02"), week, got)
				}
			}
			if got := tm.Format("2006-01"); got != month {
				mismatches++
				if mismatches <= 10 {
					t.Errorf("month mismatch for %s: postgres = %q, sqlite-derived = %q", day.Format("2006-01-02"), month, got)
				}
			}
			checked++
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("sweep rows: %v", err)
		}
		if checked != 47847 {
			t.Fatalf("sweep covered %d days, expected 47847", checked)
		}
		if mismatches > 0 {
			t.Fatalf("%d mismatches out of %d days", mismatches, checked)
		}
	})

	t.Run("SessionTimeZoneIndependence", func(t *testing.T) {
		// Bucketing must not depend on the session TimeZone: the shim
		// normalizes to UTC internally (SQLite compares UTC text).
		if _, err := sqlDB.ExecContext(ctx, `SET TIME ZONE 'America/New_York'`); err != nil {
			t.Fatalf("setting session timezone: %v", err)
		}
		defer sqlDB.ExecContext(ctx, `SET TIME ZONE 'UTC'`) //nolint:errcheck

		cases := []struct {
			input    string
			wantWeek string
			why      string
		}{
			// 2024-12-31 23:30 UTC is still 2024 in UTC (NY sees 18:30).
			{"2024-12-31 23:30:00+00", "2024-W53", "UTC instant in late December"},
			// 2025-01-01 02:00 +05 == 2024-12-31 21:00 UTC -> previous week bucket.
			{"2025-01-01 02:00:00+05", "2024-W53", "non-UTC offset crossing year boundary"},
			// Naive timestamps are interpreted as UTC (SQLite text semantics).
			{"2025-01-01 02:00:00", "2025-W00", "naive timestamp treated as UTC"},
		}
		for _, tc := range cases {
			var week string
			err := sqlDB.QueryRowContext(ctx,
				`SELECT strftime('%Y-W%W', $1::timestamptz)`, tc.input,
			).Scan(&week)
			if err != nil {
				t.Fatalf("strftime(%s): %v", tc.input, err)
			}
			if week != tc.wantWeek {
				t.Errorf("%s (%s): got %q, want %q", tc.input, tc.why, week, tc.wantWeek)
			}
		}
	})

	t.Run("UnsupportedFormatErrors", func(t *testing.T) {
		_, err := sqlDB.ExecContext(ctx, `SELECT strftime('%H', now()::timestamptz)`)
		if err == nil {
			t.Fatal("expected error for unsupported strftime format, got nil")
		}
	})
}