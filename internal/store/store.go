package store

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/pressly/goose/v3"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

const (
	DriverSQLite   = "sqlite"
	DriverPostgres = "postgres"
)

type Config struct {
	Driver      string
	SQLitePath  string
	DatabaseURL string
	Migrations  bool
}

type Store struct {
	SQL     *sql.DB
	Queries *db.Queries
	Driver  string
}

func Open(ctx context.Context, cfg Config) (*Store, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	if driver == "" {
		driver = DriverSQLite
	}

	var (
		sqlDB *sql.DB
		err   error
	)

	switch driver {
	case DriverSQLite:
		path := cfg.SQLitePath
		if path == "" {
			path = "strava_activities.db"
		}
		sqlDB, err = sql.Open("sqlite", path)
		if err != nil {
			return nil, fmt.Errorf("opening sqlite database: %w", err)
		}
		if err := configureSQLite(sqlDB); err != nil {
			sqlDB.Close()
			return nil, err
		}
		if err := checkSQLiteLock(sqlDB); err != nil {
			sqlDB.Close()
			return nil, err
		}
	case DriverPostgres:
		if cfg.DatabaseURL == "" {
			return nil, fmt.Errorf("database URL is required for postgres")
		}
		registerQuestionPostgresDriver()
		sqlDB, err = sql.Open("pgx-question", cfg.DatabaseURL)
		if err != nil {
			return nil, fmt.Errorf("opening postgres database: %w", err)
		}
		sqlDB.SetMaxOpenConns(10)
		sqlDB.SetMaxIdleConns(5)
		sqlDB.SetConnMaxLifetime(30 * time.Minute)
	default:
		return nil, fmt.Errorf("unsupported database driver %q", cfg.Driver)
	}

	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("pinging database: %w", err)
	}

	if cfg.Migrations {
		if err := MigrateUp(ctx, sqlDB, driver); err != nil {
			sqlDB.Close()
			return nil, err
		}
	}

	return &Store{
		SQL:     sqlDB,
		Queries: db.New(sqlDB),
		Driver:  driver,
	}, nil
}

func MigrateUp(ctx context.Context, sqlDB *sql.DB, driver string) error {
	dialect, migrationFS, err := migrationConfig(driver)
	if err != nil {
		return err
	}

	provider, err := goose.NewProvider(dialect, sqlDB, migrationFS)
	if err != nil {
		return fmt.Errorf("creating migration provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("running migrations: %w", err)
	}
	return nil
}

func migrationConfig(driver string) (goose.Dialect, fs.FS, error) {
	switch driver {
	case DriverSQLite:
		return goose.DialectSQLite3, os.DirFS("sql/migrations"), nil
	case DriverPostgres:
		return goose.DialectPostgres, os.DirFS("sql/postgres/migrations"), nil
	default:
		return "", nil, fmt.Errorf("unsupported database driver %q", driver)
	}
}

func configureSQLite(sqlDB *sql.DB) error {
	if _, err := sqlDB.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return fmt.Errorf("setting WAL mode: %w", err)
	}
	if _, err := sqlDB.Exec("PRAGMA busy_timeout=5000"); err != nil {
		return fmt.Errorf("setting busy timeout: %w", err)
	}
	if _, err := sqlDB.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		return fmt.Errorf("setting synchronous mode: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	return nil
}

func checkSQLiteLock(sqlDB *sql.DB) error {
	if _, err := sqlDB.Exec("PRAGMA locking_mode=EXCLUSIVE"); err != nil {
		return fmt.Errorf("another instance may be running (database locked): %w", err)
	}
	if _, err := sqlDB.Exec("BEGIN EXCLUSIVE"); err != nil {
		if strings.Contains(err.Error(), "locked") || strings.Contains(err.Error(), "busy") {
			return fmt.Errorf("another instance is already running (database is locked)")
		}
		return fmt.Errorf("checking database lock: %w", err)
	}
	if _, err := sqlDB.Exec("COMMIT"); err != nil {
		return fmt.Errorf("releasing lock check: %w", err)
	}
	return nil
}
