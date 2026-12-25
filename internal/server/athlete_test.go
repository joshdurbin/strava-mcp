package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/strava"
)

// athleteStub satisfies Querier by embedding it (nil: any other call panics,
// which would flag an unintended query) and implements only the snapshot.
type athleteStub struct {
	Querier
	row db.GetAthleteSnapshotRow
	err error
}

func (a athleteStub) GetAthleteSnapshot(context.Context) (db.GetAthleteSnapshotRow, error) {
	return a.row, a.err
}

func TestGetAthleteProfile(t *testing.T) {
	profile, _ := json.Marshal(strava.Athlete{ID: 42, Firstname: "Pat", FTP: 250, Weight: 70})
	stats, _ := json.Marshal(strava.AthleteStats{AllRunTotals: strava.ActivityTotals{Count: 10, Distance: 100000}})
	syncedAt := time.Date(2026, 12, 25, 1, 2, 3, 0, time.UTC)

	srv := &Server{queries: athleteStub{row: db.GetAthleteSnapshotRow{AthleteID: 42, Profile: profile, Stats: stats, SyncedAt: syncedAt}}}
	_, out, err := srv.getAthleteProfile(context.Background(), nil, GetAthleteProfileInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Available || out.Profile.FTP != 250 || out.Stats.AllRunTotals.Count != 10 {
		t.Fatalf("unexpected output: %+v", out)
	}
	if out.SyncedAt != "2026-12-25T01:02:03Z" {
		t.Errorf("synced_at = %q", out.SyncedAt)
	}
}

func TestGetAthleteProfileNotSyncedYet(t *testing.T) {
	srv := &Server{queries: athleteStub{err: sql.ErrNoRows}}
	_, out, err := srv.getAthleteProfile(context.Background(), nil, GetAthleteProfileInput{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Available || out.Message == "" {
		t.Fatalf("expected a not-synced message, got %+v", out)
	}
}
