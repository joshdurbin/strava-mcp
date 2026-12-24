package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/store"
	"github.com/spf13/cobra"
)

func sqliteToPostgresCmd() *cobra.Command {
	var sqlitePath string
	var postgresURL string

	cmd := &cobra.Command{
		Use:   "sqlite-to-postgres",
		Short: "Copy existing SQLite data into Postgres",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := runtimeConfig()
			if sqlitePath == "" {
				sqlitePath = cfg.DBPath
			}
			// Secret-file/env resolution last so the explicit flags win
			// (PLAN.md §3.2: in-cluster the URL arrives as a projected
			// secret file, not a CLI flag).
			if postgresURL == "" {
				postgresURL = resolveSetting("STRAVA_MCP_DATABASE_URL")
			}
			if postgresURL == "" {
				postgresURL = cfg.DatabaseURL
			}
			return migrateSQLiteToPostgres(cmd.Context(), sqlitePath, postgresURL)
		},
	}
	cmd.Flags().StringVar(&sqlitePath, "sqlite-path", "", "source SQLite database path")
	cmd.Flags().StringVar(&postgresURL, "postgres-url", "", "target Postgres database URL")
	return cmd
}

func migrateSQLiteToPostgres(ctx context.Context, sqlitePath, postgresURL string) error {
	if sqlitePath == "" {
		return fmt.Errorf("sqlite path is required")
	}
	if postgresURL == "" {
		return fmt.Errorf("postgres URL is required")
	}

	source, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		return fmt.Errorf("opening sqlite source: %w", err)
	}
	defer source.Close()

	target, err := store.Open(ctx, store.Config{
		Driver:      store.DriverPostgres,
		DatabaseURL: postgresURL,
		Migrations:  true,
	})
	if err != nil {
		return err
	}
	defer target.SQL.Close()

	tx, err := target.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting postgres transaction: %w", err)
	}
	defer tx.Rollback()

	if err := copyActivities(ctx, source, tx); err != nil {
		return err
	}
	if err := copyAuthConfig(ctx, source, tx); err != nil {
		return err
	}
	if err := copyActivityZones(ctx, source, tx); err != nil {
		return err
	}
	if err := copyZoneBuckets(ctx, source, tx); err != nil {
		return err
	}
	if err := resetPostgresSequences(ctx, tx); err != nil {
		return err
	}

	return tx.Commit()
}

func copyActivities(ctx context.Context, source *sql.DB, tx *sql.Tx) error {
	rows, err := source.QueryContext(ctx, `SELECT id, name, distance, moving_time, elapsed_time, total_elevation_gain, type, sport_type, start_date, start_date_local, timezone, average_speed, max_speed, average_cadence, average_heartrate, max_heartrate, calories, created_at, updated_at FROM activities`)
	if err != nil {
		return fmt.Errorf("reading activities: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var row struct {
			ID                 int64
			Name               string
			Distance           sql.NullFloat64
			MovingTime         sql.NullInt64
			ElapsedTime        sql.NullInt64
			TotalElevationGain sql.NullFloat64
			Type               sql.NullString
			SportType          sql.NullString
			StartDate          sql.NullTime
			StartDateLocal     sql.NullTime
			Timezone           sql.NullString
			AverageSpeed       sql.NullFloat64
			MaxSpeed           sql.NullFloat64
			AverageCadence     sql.NullFloat64
			AverageHeartrate   sql.NullFloat64
			MaxHeartrate       sql.NullFloat64
			Calories           sql.NullFloat64
			CreatedAt          sql.NullTime
			UpdatedAt          sql.NullTime
		}
		if err := rows.Scan(&row.ID, &row.Name, &row.Distance, &row.MovingTime, &row.ElapsedTime, &row.TotalElevationGain, &row.Type, &row.SportType, &row.StartDate, &row.StartDateLocal, &row.Timezone, &row.AverageSpeed, &row.MaxSpeed, &row.AverageCadence, &row.AverageHeartrate, &row.MaxHeartrate, &row.Calories, &row.CreatedAt, &row.UpdatedAt); err != nil {
			return fmt.Errorf("scanning activity: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO activities (id, name, distance, moving_time, elapsed_time, total_elevation_gain, type, sport_type, start_date, start_date_local, timezone, average_speed, max_speed, average_cadence, average_heartrate, max_heartrate, calories, created_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, distance = EXCLUDED.distance, moving_time = EXCLUDED.moving_time, elapsed_time = EXCLUDED.elapsed_time, total_elevation_gain = EXCLUDED.total_elevation_gain, type = EXCLUDED.type, sport_type = EXCLUDED.sport_type, start_date = EXCLUDED.start_date, start_date_local = EXCLUDED.start_date_local, timezone = EXCLUDED.timezone, average_speed = EXCLUDED.average_speed, max_speed = EXCLUDED.max_speed, average_cadence = EXCLUDED.average_cadence, average_heartrate = EXCLUDED.average_heartrate, max_heartrate = EXCLUDED.max_heartrate, calories = EXCLUDED.calories, created_at = EXCLUDED.created_at, updated_at = EXCLUDED.updated_at`,
			row.ID, row.Name, row.Distance, row.MovingTime, row.ElapsedTime, row.TotalElevationGain, row.Type, row.SportType, row.StartDate, row.StartDateLocal, row.Timezone, row.AverageSpeed, row.MaxSpeed, row.AverageCadence, row.AverageHeartrate, row.MaxHeartrate, row.Calories, nullTimeOrNow(row.CreatedAt), nullTimeOrNow(row.UpdatedAt)); err != nil {
			return fmt.Errorf("writing activity %d: %w", row.ID, err)
		}
	}
	return rows.Err()
}

func copyAuthConfig(ctx context.Context, source *sql.DB, tx *sql.Tx) error {
	rows, err := source.QueryContext(ctx, `SELECT id, client_id, client_secret, access_token, refresh_token, expires_at, created_at, updated_at FROM auth_config`)
	if err != nil {
		return fmt.Errorf("reading auth_config: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var clientID, clientSecret string
		var accessToken, refreshToken sql.NullString
		var expiresAt sql.NullInt64
		var createdAt, updatedAt sql.NullTime
		if err := rows.Scan(&id, &clientID, &clientSecret, &accessToken, &refreshToken, &expiresAt, &createdAt, &updatedAt); err != nil {
			return fmt.Errorf("scanning auth_config: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO auth_config (id, client_id, client_secret, access_token, refresh_token, expires_at, created_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
ON CONFLICT (id) DO UPDATE SET client_id = EXCLUDED.client_id, client_secret = EXCLUDED.client_secret, access_token = EXCLUDED.access_token, refresh_token = EXCLUDED.refresh_token, expires_at = EXCLUDED.expires_at, created_at = EXCLUDED.created_at, updated_at = EXCLUDED.updated_at`,
			id, clientID, clientSecret, accessToken, refreshToken, expiresAt, nullTimeOrNow(createdAt), nullTimeOrNow(updatedAt)); err != nil {
			return fmt.Errorf("writing auth_config: %w", err)
		}
	}
	return rows.Err()
}

func copyActivityZones(ctx context.Context, source *sql.DB, tx *sql.Tx) error {
	rows, err := source.QueryContext(ctx, `SELECT id, activity_id, zone_type, sensor_based, created_at FROM activity_zones`)
	if err != nil {
		return fmt.Errorf("reading activity_zones: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id, activityID, sensorBased int64
		var zoneType string
		var createdAt sql.NullTime
		if err := rows.Scan(&id, &activityID, &zoneType, &sensorBased, &createdAt); err != nil {
			return fmt.Errorf("scanning activity_zone: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO activity_zones (id, activity_id, zone_type, sensor_based, created_at)
VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (activity_id, zone_type) DO UPDATE SET sensor_based = EXCLUDED.sensor_based, created_at = EXCLUDED.created_at`,
			id, activityID, zoneType, sensorBased, nullTimeOrNow(createdAt)); err != nil {
			return fmt.Errorf("writing activity_zone %d: %w", id, err)
		}
	}
	return rows.Err()
}

func copyZoneBuckets(ctx context.Context, source *sql.DB, tx *sql.Tx) error {
	rows, err := source.QueryContext(ctx, `SELECT id, activity_zone_id, zone_number, min_value, max_value, time_seconds FROM zone_buckets`)
	if err != nil {
		return fmt.Errorf("reading zone_buckets: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id, activityZoneID, zoneNumber, minValue, maxValue, timeSeconds int64
		if err := rows.Scan(&id, &activityZoneID, &zoneNumber, &minValue, &maxValue, &timeSeconds); err != nil {
			return fmt.Errorf("scanning zone_bucket: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO zone_buckets (id, activity_zone_id, zone_number, min_value, max_value, time_seconds)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (id) DO UPDATE SET activity_zone_id = EXCLUDED.activity_zone_id, zone_number = EXCLUDED.zone_number, min_value = EXCLUDED.min_value, max_value = EXCLUDED.max_value, time_seconds = EXCLUDED.time_seconds`,
			id, activityZoneID, zoneNumber, minValue, maxValue, timeSeconds); err != nil {
			return fmt.Errorf("writing zone_bucket %d: %w", id, err)
		}
	}
	return rows.Err()
}

func resetPostgresSequences(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`SELECT setval(pg_get_serial_sequence('activity_zones', 'id'), COALESCE((SELECT MAX(id) FROM activity_zones), 1), true)`,
		`SELECT setval(pg_get_serial_sequence('zone_buckets', 'id'), COALESCE((SELECT MAX(id) FROM zone_buckets), 1), true)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("resetting postgres sequence: %w", err)
		}
	}
	return nil
}

func nullTimeOrNow(value sql.NullTime) time.Time {
	if value.Valid {
		return value.Time
	}
	return time.Now()
}
