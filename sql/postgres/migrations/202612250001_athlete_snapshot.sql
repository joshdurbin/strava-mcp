-- +goose Up
-- Single-row snapshot of the configured athlete's profile and Strava-computed
-- totals. Written by the Temporal athlete-sync workflow, read by the MCP
-- server. The CHECK keeps this a one-athlete database by construction.
CREATE TABLE athlete_snapshot (
    singleton  boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    athlete_id bigint NOT NULL,
    profile    jsonb NOT NULL,
    stats      jsonb NOT NULL,
    synced_at  timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE athlete_snapshot;
