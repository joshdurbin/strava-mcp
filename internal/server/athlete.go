package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/logging"
	"github.com/joshdurbin/strava-mcp/internal/strava"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// AthleteQuerier is the extra query surface for the athlete snapshot tool.
type AthleteQuerier interface {
	GetAthleteSnapshot(ctx context.Context) (db.GetAthleteSnapshotRow, error)
}

// GetAthleteProfileInput has no parameters: the server serves one athlete.
type GetAthleteProfileInput struct{}

// AthleteProfileOutput is the get_athlete_profile result.
type AthleteProfileOutput struct {
	Available bool                 `json:"available"`
	Message   string               `json:"message,omitempty"`
	SyncedAt  string               `json:"synced_at,omitempty"`
	Profile   *strava.Athlete      `json:"profile,omitempty"`
	Stats     *strava.AthleteStats `json:"stats,omitempty"`
}

func (s *Server) registerAthleteTools() {
	logging.Debug("Registering tool", "name", "get_athlete_profile")
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "get_athlete_profile",
		Description: `Get the athlete's Strava profile and Strava-computed totals.

Use when:
- User asks about their profile, weight, FTP, or location
- User wants Strava's own recent (4-week), year-to-date, or all-time totals for rides, runs, and swims
- User wants the biggest ride distance or biggest climb on record

Parameters: none (this server serves a single athlete).

Returns: profile (name, location, weight in kg, FTP, units preference) and totals per sport (count, distance in meters, moving/elapsed time in seconds, elevation gain in meters) for recent, year-to-date, and all-time windows, plus when the snapshot was last synced.

Note: totals come from Strava's own aggregates, refreshed every few hours; for exact figures over arbitrary periods use get_training_summary.

Example: {}`,
		Annotations: &mcp.ToolAnnotations{
			Title:           "Get Athlete Profile",
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			OpenWorldHint:   ptr(false),
			DestructiveHint: ptr(false),
		},
	}, s.getAthleteProfile)
}

func (s *Server) getAthleteProfile(ctx context.Context, req *mcp.CallToolRequest, input GetAthleteProfileInput) (*mcp.CallToolResult, AthleteProfileOutput, error) {
	logging.Info("MCP tool call", "tool", "get_athlete_profile")

	queries, ok := s.queries.(AthleteQuerier)
	if !ok {
		return nil, AthleteProfileOutput{}, NewInternalError("athlete queries are not available")
	}

	row, err := queries.GetAthleteSnapshot(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, AthleteProfileOutput{Message: "the athlete profile has not been synced yet"}, nil
	}
	if err != nil {
		logging.Error("get_athlete_profile failed", "error", err)
		return nil, AthleteProfileOutput{}, fmt.Errorf("querying athlete snapshot: %w", err)
	}

	var profile strava.Athlete
	if err := json.Unmarshal(row.Profile, &profile); err != nil {
		return nil, AthleteProfileOutput{}, fmt.Errorf("decoding athlete profile: %w", err)
	}
	var stats strava.AthleteStats
	if err := json.Unmarshal(row.Stats, &stats); err != nil {
		return nil, AthleteProfileOutput{}, fmt.Errorf("decoding athlete stats: %w", err)
	}

	return nil, AthleteProfileOutput{
		Available: true,
		SyncedAt:  row.SyncedAt.UTC().Format(time.RFC3339),
		Profile:   &profile,
		Stats:     &stats,
	}, nil
}
