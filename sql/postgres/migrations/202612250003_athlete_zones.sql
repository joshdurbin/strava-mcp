-- +goose Up
-- Athlete-level heart rate / power zone settings from /athlete/zones. '{}'
-- means "not synced or not permitted" (the call needs profile:read_all).
ALTER TABLE athlete_snapshot ADD COLUMN zones jsonb NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE athlete_snapshot DROP COLUMN zones;
