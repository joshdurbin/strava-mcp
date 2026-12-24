package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/pressly/goose/v3"

	// Registers the "pgx" database/sql driver (PLAN.md §2: Postgres is the
	// only supported engine).
	_ "github.com/jackc/pgx/v5/stdlib"
)

// migrationsDir is repo-relative, so binaries must run with the repository
// root (or the sql/ tree) as their working directory — this is why the
// Dockerfile copies sql/ and sets WORKDIR /.
const migrationsDir = "sql/postgres/migrations"

// Open connects to Postgres and optionally applies goose migrations. The
// pool is sized for the small single-node deployments this server targets
// (PLAN.md §5.2); serve and worker processes share the same defaults.
func Open(ctx context.Context, databaseURL string, migrations bool) (*sql.DB, error) {
	if databaseURL == "" {
		return nil, fmt.Errorf("a Postgres connection string is required: set --database-url or the STRAVA_MCP_DATABASE_URL environment variable (in-cluster this arrives as the projected DATABASE_URL secret file)")
	}

	sqlDB, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("opening postgres database: %w", err)
	}
	sqlDB.SetMaxOpenConns(10)
	sqlDB.SetMaxIdleConns(5)
	sqlDB.SetConnMaxLifetime(30 * time.Minute)

	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("pinging postgres database: %w", err)
	}

	if migrations {
		provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS(migrationsDir))
		if err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("creating migration provider: %w", err)
		}
		if _, err := provider.Up(ctx); err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("running migrations: %w", err)
		}
	}

	return sqlDB, nil
}
