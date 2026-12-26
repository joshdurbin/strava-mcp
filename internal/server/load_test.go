package server

import (
	"context"
	"database/sql"
	"math"
	"testing"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/db"
)

func TestActivityLoad(t *testing.T) {
	// One hour at threshold heart rate scores 100.
	if got, est := activityLoad(3600, 162, 162); math.Abs(got-100) > 1e-9 || est {
		t.Errorf("at threshold: got %v est=%v", got, est)
	}
	// No heart rate: moderate-effort fallback, flagged as estimated.
	if got, est := activityLoad(3600, 0, 162); math.Abs(got-36) > 1e-9 || !est {
		t.Errorf("fallback: got %v est=%v", got, est)
	}
	// Intensity is clamped so a bad reading cannot explode the model.
	if got, _ := activityLoad(3600, 400, 162); got > 170 {
		t.Errorf("unclamped intensity: %v", got)
	}
}

// With a constant daily load both averages converge on it, so form -> 0; a
// sudden hard block raises fatigue faster than fitness (negative form).
func TestComputeForm(t *testing.T) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	first := now.AddDate(0, 0, -400)
	daily := map[dayKey]float64{}
	for d := first; !d.After(now); d = d.AddDate(0, 0, 1) {
		daily[dayOf(d)] = 50
	}
	cur, ramp, _, weekly := computeForm(daily, first, now, 90)
	if math.Abs(cur.Fitness-50) > 0.5 || math.Abs(cur.Form) > 0.5 || math.Abs(ramp) > 0.5 {
		t.Fatalf("steady load: %+v ramp=%v", cur, ramp)
	}
	if len(weekly) < 12 || weekly[len(weekly)-1].Date != "2026-12-25" {
		t.Fatalf("weekly samples: %d last=%v", len(weekly), weekly[len(weekly)-1])
	}

	for i := 0; i < 7; i++ {
		daily[dayOf(now.AddDate(0, 0, -i))] = 150
	}
	cur, ramp, _, _ = computeForm(daily, first, now, 90)
	if cur.Form >= -10 || ramp <= 0 || cur.Fatigue <= cur.Fitness {
		t.Fatalf("hard week: %+v ramp=%v", cur, ramp)
	}
}

type loadStub struct {
	Querier
	rows  []db.GetLoadInputsRow
	maxHR float64
	got   db.GetLoadInputsParams
}

func (l *loadStub) GetLoadInputs(_ context.Context, p db.GetLoadInputsParams) ([]db.GetLoadInputsRow, error) {
	l.got = p
	return l.rows, nil
}
func (l *loadStub) GetMaxHeartrate(context.Context) (float64, error) { return l.maxHR, nil }

func TestGetFitnessForm(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	var rows []db.GetLoadInputsRow
	for i := 1; i <= 60; i += 2 {
		hr := sql.NullFloat64{Float64: 150, Valid: i%4 != 1} // some rides without HR
		rows = append(rows, db.GetLoadInputsRow{
			StartDate:        sql.NullTime{Time: now.AddDate(0, 0, -i), Valid: true},
			MovingTime:       sql.NullInt64{Int64: 3600, Valid: true},
			AverageHeartrate: hr,
		})
	}
	stub := &loadStub{rows: rows, maxHR: 180}
	srv := &Server{queries: stub}
	_, out, err := srv.fitnessFormAt(context.Background(), GetFitnessFormInput{Days: 60, Type: "Run"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !stub.got.Type.Valid || stub.got.Type.String != "Run" {
		t.Errorf("type filter not passed: %+v", stub.got)
	}
	if out.Activities != 30 || out.ActivitiesNoHR == 0 || out.Fitness <= 0 || out.Status == "" || len(out.Weekly) == 0 {
		t.Fatalf("unexpected output: %+v", out)
	}
	if out.ThresholdHR != 162 {
		t.Errorf("threshold = %v, want 162", out.ThresholdHR)
	}
}

func TestGetFitnessForm_NoData(t *testing.T) {
	srv := &Server{queries: &loadStub{}}
	_, out, err := srv.fitnessFormAt(context.Background(), GetFitnessFormInput{}, time.Now())
	if err != nil || out.Message == "" {
		t.Fatalf("err=%v out=%+v", err, out)
	}
}
