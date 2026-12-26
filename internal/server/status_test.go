package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/strava"
)

type statusStub struct {
	athleteStub
	status     db.GetSyncStatusRow
	statusErr  error
	with, wout int64
}

func (s statusStub) GetSyncStatus(context.Context) (db.GetSyncStatusRow, error) {
	return s.status, s.statusErr
}
func (s statusStub) CountActivitiesWithZones(context.Context) (int64, error)    { return s.with, nil }
func (s statusStub) CountActivitiesWithoutZones(context.Context) (int64, error) { return s.wout, nil }

func snapshotRow(t *testing.T, profile strava.Athlete, zones any) db.GetAthleteSnapshotRow {
	t.Helper()
	p, _ := json.Marshal(profile)
	z, _ := json.Marshal(zones)
	return db.GetAthleteSnapshotRow{AthleteID: profile.ID, Profile: p, Stats: []byte("{}"), Zones: z, SyncedAt: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)}
}

func TestGetGear(t *testing.T) {
	row := snapshotRow(t, strava.Athlete{ID: 1,
		Bikes: []strava.Gear{{ID: "b1", Name: "Road", Primary: true, Distance: 12345000}},
		Shoes: []strava.Gear{{ID: "g1", Name: "Pegasus", Distance: 500000}},
	}, map[string]any{})
	srv := &Server{queries: athleteStub{row: row}}
	_, out, err := srv.getGear(context.Background(), nil, GearInput{})
	if err != nil || !out.Available {
		t.Fatalf("err=%v out=%+v", err, out)
	}
	if len(out.Bikes) != 1 || out.Bikes[0].DistanceKm != 12345 || len(out.Shoes) != 1 {
		t.Fatalf("unexpected gear: %+v", out)
	}
}

func TestGetGear_NoSnapshotAndNoGear(t *testing.T) {
	srv := &Server{queries: athleteStub{err: sql.ErrNoRows}}
	_, out, err := srv.getGear(context.Background(), nil, GearInput{})
	if err != nil || out.Available || out.Message == "" || out.Bikes == nil {
		t.Fatalf("err=%v out=%+v", err, out)
	}
	srv = &Server{queries: athleteStub{row: snapshotRow(t, strava.Athlete{ID: 1}, map[string]any{})}}
	_, out, _ = srv.getGear(context.Background(), nil, GearInput{})
	if !out.Available || out.Message == "" {
		t.Fatalf("want an explanatory message for empty gear: %+v", out)
	}
}

func TestGetGear_QueryError(t *testing.T) {
	srv := &Server{queries: athleteStub{err: errors.New("boom")}}
	if _, _, err := srv.getGear(context.Background(), nil, GearInput{}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestGetAthleteZones(t *testing.T) {
	zones := strava.AthleteZones{
		HeartRate: &strava.ZoneSet{CustomZones: true, Zones: []strava.ZoneRange{{Min: 0, Max: 120}, {Min: 121, Max: -1}}},
	}
	srv := &Server{queries: athleteStub{row: snapshotRow(t, strava.Athlete{ID: 1, FTP: 250}, zones)}}
	_, out, err := srv.getAthleteZones(context.Background(), nil, AthleteZonesInput{})
	if err != nil || !out.Available || out.FTP != 250 || len(out.Zones.HeartRate.Zones) != 2 {
		t.Fatalf("err=%v out=%+v", err, out)
	}
}

func TestGetAthleteZones_NotAvailable(t *testing.T) {
	srv := &Server{queries: athleteStub{row: snapshotRow(t, strava.Athlete{ID: 1}, map[string]any{})}}
	_, out, err := srv.getAthleteZones(context.Background(), nil, AthleteZonesInput{})
	if err != nil || out.Available || out.Message == "" {
		t.Fatalf("err=%v out=%+v", err, out)
	}
	srv = &Server{queries: athleteStub{err: sql.ErrNoRows}}
	_, out, err = srv.getAthleteZones(context.Background(), nil, AthleteZonesInput{})
	if err != nil || out.Available || out.Message == "" {
		t.Fatalf("no snapshot: err=%v out=%+v", err, out)
	}
}

func TestHealth(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	stub := statusStub{
		athleteStub: athleteStub{row: snapshotRow(t, strava.Athlete{ID: 1}, map[string]any{})},
		status:      db.GetSyncStatusRow{ActivityCount: 100, LatestActivityStart: now, LastWrite: now},
		with:        60, wout: 40,
	}
	srv := &Server{queries: stub}
	_, out, err := srv.health(context.Background(), nil, HealthInput{})
	if err != nil || out.Status != "ok" || out.ActivityCount != 100 || out.ActivitiesWithoutZones != 40 || out.AthleteSnapshotSyncedAt == "" {
		t.Fatalf("err=%v out=%+v", err, out)
	}
	if len(out.Notes) == 0 {
		t.Error("expected a note about pending zone data")
	}
}

func TestHealth_EmptyAndDegraded(t *testing.T) {
	empty := statusStub{athleteStub: athleteStub{err: sql.ErrNoRows}, status: db.GetSyncStatusRow{LatestActivityStart: time.Unix(0, 0)}}
	_, out, _ := (&Server{queries: empty}).health(context.Background(), nil, HealthInput{})
	if out.Status != "empty" || out.LatestActivityStart != "" {
		t.Fatalf("empty: %+v", out)
	}
	bad := statusStub{statusErr: errors.New("db down")}
	_, out, err := (&Server{queries: bad}).health(context.Background(), nil, HealthInput{})
	if err != nil || out.Status != "degraded" {
		t.Fatalf("degraded: err=%v out=%+v", err, out)
	}
}

type searchStub struct {
	Querier
	got  db.SearchActivitiesParams
	rows []db.Activity
}

func (s *searchStub) SearchActivities(_ context.Context, p db.SearchActivitiesParams) ([]db.Activity, error) {
	s.got = p
	return s.rows, nil
}

// A full page reports next_offset and the sport_type/offset filters reach the
// query; a short page ends paging.
func TestFindActivities_PagingAndSportType(t *testing.T) {
	stub := &searchStub{rows: []db.Activity{{ID: 1}, {ID: 2}}}
	srv := &Server{queries: stub}
	_, out, err := srv.findActivities(context.Background(), nil, FindActivitiesInput{SportType: "TrailRun", Limit: 2, Offset: 4})
	if err != nil {
		t.Fatal(err)
	}
	if !stub.got.SportType.Valid || stub.got.SportType.String != "TrailRun" || stub.got.Offset != 4 || stub.got.Limit != 2 {
		t.Fatalf("query params: %+v", stub.got)
	}
	if out.NextOffset == nil || *out.NextOffset != 6 {
		t.Fatalf("next_offset = %v, want 6", out.NextOffset)
	}

	stub.rows = stub.rows[:1]
	_, out, _ = srv.findActivities(context.Background(), nil, FindActivitiesInput{Limit: 2})
	if out.NextOffset != nil {
		t.Fatalf("short page must not set next_offset: %v", *out.NextOffset)
	}
}
