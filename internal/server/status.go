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

// StatusQuerier is what the health tool needs beyond the athlete snapshot.
type StatusQuerier interface {
	GetSyncStatus(ctx context.Context) (db.GetSyncStatusRow, error)
	CountActivitiesWithZones(ctx context.Context) (int64, error)
	CountActivitiesWithoutZones(ctx context.Context) (int64, error)
	GetAthleteSnapshot(ctx context.Context) (db.GetAthleteSnapshotRow, error)
}

// HealthInput has no parameters.
type HealthInput struct{}

// HealthOutput reports data freshness. It never calls Strava.
type HealthOutput struct {
	Status                  string   `json:"status"`
	ActivityCount           int64    `json:"activity_count"`
	LatestActivityStart     string   `json:"latest_activity_start,omitempty"`
	LastActivityWrite       string   `json:"last_activity_write,omitempty"`
	AthleteSnapshotSyncedAt string   `json:"athlete_snapshot_synced_at,omitempty"`
	ActivitiesWithZones     int64    `json:"activities_with_zones"`
	ActivitiesWithoutZones  int64    `json:"activities_without_zones"`
	Notes                   []string `json:"notes,omitempty"`
}

func isoOrEmpty(t time.Time) string {
	if t.IsZero() || t.Unix() == 0 {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (s *Server) registerStatusTools() {
	logging.Debug("Registering tool", "name", "health")
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "health",
		Description: `Report whether the synced Strava data is present and how fresh it is.

Use when:
- User asks whether the data is up to date, or why something is missing
- A result looks empty or stale and you want to check the sync before answering

Parameters: none.

Returns: status ("ok", "empty" before the first sync, or "degraded" if the database could not be read), activity count, start time of the newest activity, when activities were last written, when the athlete profile was last synced, and how many activities have (or still lack) heart rate / power zone data.

Note: reads only the local database; it never calls Strava. Zone data backfills slowly because Strava limits API requests.

Example: {}`,
		Annotations: &mcp.ToolAnnotations{
			Title:           "Data Health",
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			OpenWorldHint:   ptr(false),
			DestructiveHint: ptr(false),
		},
	}, s.health)
}

func (s *Server) health(ctx context.Context, req *mcp.CallToolRequest, input HealthInput) (*mcp.CallToolResult, HealthOutput, error) {
	logging.Info("MCP tool call", "tool", "health")

	q, ok := s.queries.(StatusQuerier)
	if !ok {
		return nil, HealthOutput{}, NewInternalError("status queries are not available")
	}

	row, err := q.GetSyncStatus(ctx)
	if err != nil {
		logging.Error("health: reading sync status failed", "error", err)
		return nil, HealthOutput{Status: "degraded", Notes: []string{"the database could not be read"}}, nil
	}
	out := HealthOutput{
		Status:              "ok",
		ActivityCount:       row.ActivityCount,
		LatestActivityStart: isoOrEmpty(row.LatestActivityStart),
		LastActivityWrite:   isoOrEmpty(row.LastWrite),
	}
	if row.ActivityCount == 0 {
		out.Status = "empty"
		out.Notes = append(out.Notes, "no activities synced yet; the first delta sync may still be running")
	}
	if with, err := q.CountActivitiesWithZones(ctx); err == nil {
		out.ActivitiesWithZones = with
	}
	if without, err := q.CountActivitiesWithoutZones(ctx); err == nil {
		out.ActivitiesWithoutZones = without
		if without > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d activities are still waiting for zone data", without))
		}
	}
	snap, err := q.GetAthleteSnapshot(ctx)
	switch {
	case err == nil:
		out.AthleteSnapshotSyncedAt = isoOrEmpty(snap.SyncedAt)
	case errors.Is(err, sql.ErrNoRows):
		out.Notes = append(out.Notes, "the athlete profile has not been synced yet")
	}
	return nil, out, nil
}

// GearInput has no parameters.
type GearInput struct{}

// GearItem is one bike or pair of shoes.
type GearItem struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Primary    bool    `json:"primary"`
	Retired    bool    `json:"retired,omitempty"`
	DistanceKm float64 `json:"distance_km"`
}

// GearOutput is the get_gear result.
type GearOutput struct {
	Available bool       `json:"available"`
	Message   string     `json:"message,omitempty"`
	SyncedAt  string     `json:"synced_at,omitempty"`
	Bikes     []GearItem `json:"bikes"`
	Shoes     []GearItem `json:"shoes"`
}

func gearItems(in []strava.Gear) []GearItem {
	out := make([]GearItem, 0, len(in))
	for _, g := range in {
		out = append(out, GearItem{ID: g.ID, Name: g.Name, Primary: g.Primary, Retired: g.Retired, DistanceKm: g.Distance / 1000})
	}
	return out
}

// AthleteZonesInput has no parameters.
type AthleteZonesInput struct{}

// AthleteZonesOutput is the get_athlete_zones result.
type AthleteZonesOutput struct {
	Available bool                 `json:"available"`
	Message   string               `json:"message,omitempty"`
	SyncedAt  string               `json:"synced_at,omitempty"`
	Zones     *strava.AthleteZones `json:"zones,omitempty"`
	FTP       int                  `json:"ftp,omitempty"`
}

func (s *Server) registerAthleteDetailTools() {
	logging.Debug("Registering tool", "name", "get_gear")
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "get_gear",
		Description: `List the athlete's bikes and shoes with lifetime distance.

Use when:
- User asks how many kilometers are on a bike or pair of shoes
- User wants to know which gear is primary, or whether shoes need replacing

Parameters: none (this server serves a single athlete).

Returns: bikes and shoes, each with id, name, primary flag, retired flag when set, and lifetime distance in kilometers, plus when the profile was last synced.

Note: distances come from Strava's gear totals on the profile and are refreshed every few hours. Per-activity gear is not stored, so this cannot break gear use down by period.

Example: {}`,
		Annotations: &mcp.ToolAnnotations{
			Title:           "Get Gear",
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			OpenWorldHint:   ptr(false),
			DestructiveHint: ptr(false),
		},
	}, s.getGear)

	logging.Debug("Registering tool", "name", "get_athlete_zones")
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "get_athlete_zones",
		Description: `Get the athlete's configured heart rate and power zone boundaries.

Use when:
- User asks what their heart rate zones or power zones are
- User wants to interpret zone time from analyze_zones or get_activity_zones

Parameters: none (this server serves a single athlete).

Returns: heart rate zones and power zones as min/max ranges (heart rate in bpm, power in watts; a max of -1 means no upper limit), whether each set is custom or Strava-computed, and the athlete's FTP from the profile when set.

Note: this is the configuration, not time spent in each zone (use analyze_zones for that). Zones need the profile:read_all scope; if it is missing, available is false with an explanation.

Example: {}`,
		Annotations: &mcp.ToolAnnotations{
			Title:           "Get Athlete Zones",
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			OpenWorldHint:   ptr(false),
			DestructiveHint: ptr(false),
		},
	}, s.getAthleteZones)
}

func (s *Server) getGear(ctx context.Context, req *mcp.CallToolRequest, input GearInput) (*mcp.CallToolResult, GearOutput, error) {
	logging.Info("MCP tool call", "tool", "get_gear")
	q, ok := s.queries.(AthleteQuerier)
	if !ok {
		return nil, GearOutput{}, NewInternalError("athlete queries are not available")
	}
	row, err := q.GetAthleteSnapshot(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, GearOutput{Bikes: []GearItem{}, Shoes: []GearItem{}, Message: "the athlete profile has not been synced yet"}, nil
	}
	if err != nil {
		return nil, GearOutput{}, fmt.Errorf("querying athlete snapshot: %w", err)
	}
	var profile strava.Athlete
	if err := json.Unmarshal(row.Profile, &profile); err != nil {
		return nil, GearOutput{}, fmt.Errorf("decoding athlete profile: %w", err)
	}
	out := GearOutput{Available: true, SyncedAt: isoOrEmpty(row.SyncedAt), Bikes: gearItems(profile.Bikes), Shoes: gearItems(profile.Shoes)}
	if len(out.Bikes) == 0 && len(out.Shoes) == 0 {
		out.Message = "no gear is recorded on the profile (it may predate the next athlete sync)"
	}
	return nil, out, nil
}

func (s *Server) getAthleteZones(ctx context.Context, req *mcp.CallToolRequest, input AthleteZonesInput) (*mcp.CallToolResult, AthleteZonesOutput, error) {
	logging.Info("MCP tool call", "tool", "get_athlete_zones")
	q, ok := s.queries.(AthleteQuerier)
	if !ok {
		return nil, AthleteZonesOutput{}, NewInternalError("athlete queries are not available")
	}
	row, err := q.GetAthleteSnapshot(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, AthleteZonesOutput{Message: "the athlete profile has not been synced yet"}, nil
	}
	if err != nil {
		return nil, AthleteZonesOutput{}, fmt.Errorf("querying athlete snapshot: %w", err)
	}
	var profile strava.Athlete
	if err := json.Unmarshal(row.Profile, &profile); err != nil {
		return nil, AthleteZonesOutput{}, fmt.Errorf("decoding athlete profile: %w", err)
	}
	var zones strava.AthleteZones
	if err := json.Unmarshal(row.Zones, &zones); err != nil {
		return nil, AthleteZonesOutput{}, fmt.Errorf("decoding athlete zones: %w", err)
	}
	out := AthleteZonesOutput{SyncedAt: isoOrEmpty(row.SyncedAt), FTP: profile.FTP}
	if zones.HeartRate == nil && zones.Power == nil {
		out.Message = "zone settings are not available: the Strava token may lack the profile:read_all scope, or the profile has not been re-synced since zones were added"
		return nil, out, nil
	}
	out.Available = true
	out.Zones = &zones
	return nil, out, nil
}
