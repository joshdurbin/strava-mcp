package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	// Registers the "pgx" database/sql driver (PLAN.md §2: Postgres is the
	// only supported engine).
	_ "github.com/jackc/pgx/v5/stdlib"
)

// migrationsDir is repo-relative, so binaries must run with the repository
// root (or the sql/ tree) as their working directory — this is why the
// Dockerfile copies sql/ and sets WORKDIR /.
const migrationsDir = "sql/postgres/migrations"

// ErrSchemaOutOfDate means unapplied migrations exist. Application roles
// (serve, worker, auth bootstrap) never migrate: schema changes belong to the
// dedicated `migrate up` run, which finishes before they start.
var ErrSchemaOutOfDate = errors.New("database schema is out of date: run `strava-mcp migrate up` first")

// Open connects to Postgres. It never changes the schema; see Migrate and
// EnsureSchemaCurrent. The pool is sized for the small single-node
// deployments this server targets; serve and worker processes share the same
// defaults.
func Open(ctx context.Context, databaseURL string) (*sql.DB, error) {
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
	return sqlDB, nil
}

// Migrate applies all pending goose migrations. A Postgres session advisory
// lock serializes concurrent runs (e.g. a retried Job overlapping its
// predecessor), so DDL never races.
func Migrate(ctx context.Context, sqlDB *sql.DB) error {
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("creating migration locker: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS(migrationsDir),
		goose.WithSessionLocker(locker))
	if err != nil {
		return fmt.Errorf("creating migration provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("running migrations: %w", err)
	}
	return nil
}

// EnsureSchemaCurrent fails fast with ErrSchemaOutOfDate when migrations are
// pending, instead of letting queries fail later with missing tables/columns.
func EnsureSchemaCurrent(ctx context.Context, sqlDB *sql.DB) error {
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS(migrationsDir))
	if err != nil {
		return fmt.Errorf("creating migration provider: %w", err)
	}
	pending, err := provider.HasPending(ctx)
	if err != nil {
		return fmt.Errorf("checking for pending migrations: %w", err)
	}
	if pending {
		return ErrSchemaOutOfDate
	}
	return nil
}
