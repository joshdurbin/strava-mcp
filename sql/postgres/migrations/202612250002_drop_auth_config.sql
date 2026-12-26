-- +goose Up
-- Strava credentials and tokens live only in the Kubernetes auth Secret
-- (ADR 0013); they are no longer stored in Postgres.
DROP TABLE IF EXISTS auth_config;

-- +goose Down
CREATE TABLE IF NOT EXISTS auth_config (
    id BIGINT PRIMARY KEY CHECK (id = 1),
    client_id TEXT NOT NULL,
    client_secret TEXT NOT NULL,
    access_token TEXT,
    refresh_token TEXT,
    expires_at BIGINT,
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);
