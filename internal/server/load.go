package server

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/logging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// LoadQuerier is what the fitness/form tool needs.
type LoadQuerier interface {
	GetLoadInputs(ctx context.Context, arg db.GetLoadInputsParams) ([]db.GetLoadInputsRow, error)
	GetMaxHeartrate(ctx context.Context) (float64, error)
}

const (
	fitnessDays = 42 // CTL time constant
	fatigueDays = 7  // ATL time constant
	// warmupDays of history before the reported window let the averages settle.
	warmupDays = 180
	// Activities without heart rate are scored as a moderate effort.
	fallbackIntensity = 0.6
	// Threshold heart rate is estimated as this fraction of the highest
	// heart rate ever recorded; there is no power data to anchor it.
	thresholdFraction = 0.9
)

// GetFitnessFormInput is the get_fitness_form request.
type GetFitnessFormInput struct {
	Days int    `json:"days,omitempty" jsonschema:"Length of the reported window in days. Range: 14-365. Default: 90."`
	Type string `json:"type,omitempty" jsonschema:"Only count this activity type (Run, Ride, Swim, ...). Leave empty to include all training."`
}

// FormPoint is one sample of the model.
type FormPoint struct {
	Date    string  `json:"date"`
	Load    float64 `json:"week_load"`
	Fitness float64 `json:"fitness_ctl"`
	Fatigue float64 `json:"fatigue_atl"`
	Form    float64 `json:"form_tsb"`
}

// FitnessFormOutput is the get_fitness_form result.
type FitnessFormOutput struct {
	Message        string      `json:"message,omitempty"`
	Date           string      `json:"date,omitempty"`
	Fitness        float64     `json:"fitness_ctl"`
	Fatigue        float64     `json:"fatigue_atl"`
	Form           float64     `json:"form_tsb"`
	RampPerWeek    float64     `json:"fitness_ramp_per_week"`
	PeakFitness    float64     `json:"peak_fitness_in_window"`
	Status         string      `json:"status,omitempty"`
	RampNote       string      `json:"ramp_note,omitempty"`
	Weekly         []FormPoint `json:"weekly,omitempty"`
	Activities     int         `json:"activities_counted"`
	ActivitiesNoHR int         `json:"activities_without_heart_rate"`
	ThresholdHR    float64     `json:"estimated_threshold_hr_bpm,omitempty"`
	Method         string      `json:"method"`
}

// activityLoad scores one activity as hours x IF^2 x 100, where IF is average
// heart rate over estimated threshold heart rate (an hrTSS-style proxy).
// estimated is true when no heart rate was available.
func activityLoad(movingSeconds int64, avgHR, thresholdHR float64) (score float64, estimated bool) {
	hours := float64(movingSeconds) / 3600
	intensity := fallbackIntensity
	if avgHR > 0 && thresholdHR > 0 {
		intensity = math.Min(math.Max(avgHR/thresholdHR, 0.3), 1.3)
	} else {
		estimated = true
	}
	return hours * intensity * intensity * 100, estimated
}

type dayKey = string

func dayOf(t time.Time) dayKey { return t.UTC().Format("2006-01-02") }

// computeForm runs the exponentially weighted fitness/fatigue model over
// daily loads from the first load day through now, and returns the state at
// now plus weekly samples across the last windowDays.
func computeForm(daily map[dayKey]float64, first, now time.Time, windowDays int) (cur FormPoint, rampPerWeek, peak float64, weekly []FormPoint) {
	kf := 1 - math.Exp(-1.0/fitnessDays)
	ka := 1 - math.Exp(-1.0/fatigueDays)
	var ctl, atl float64
	windowStart := now.AddDate(0, 0, -windowDays)
	history := map[dayKey]FormPoint{}
	var weekLoad float64

	for d := first.UTC().Truncate(24 * time.Hour); !d.After(now); d = d.AddDate(0, 0, 1) {
		load := daily[dayOf(d)]
		ctl += (load - ctl) * kf
		atl += (load - atl) * ka
		p := FormPoint{Date: dayOf(d), Fitness: ctl, Fatigue: atl, Form: ctl - atl}
		history[p.Date] = p
		if !d.Before(windowStart) {
			weekLoad += load
			if ctl > peak {
				peak = ctl
			}
			if int(now.Sub(d).Hours()/24)%7 == 0 { // weekly samples ending today
				p.Load = weekLoad
				weekLoad = 0
				weekly = append(weekly, p)
			}
		}
		cur = p
	}
	if prev, ok := history[dayOf(now.AddDate(0, 0, -7))]; ok {
		rampPerWeek = cur.Fitness - prev.Fitness
	}
	return cur, rampPerWeek, peak, weekly
}

func formStatus(tsb float64) string {
	switch {
	case tsb < -30:
		return "high fatigue: well above sustainable load, recovery is advisable"
	case tsb < -10:
		return "productive: carrying fatigue while building fitness"
	case tsb <= 5:
		return "neutral: fatigue and fitness roughly balanced"
	case tsb <= 25:
		return "fresh: rested relative to recent training"
	default:
		return "very fresh: a long stretch of low load, fitness may be fading"
	}
}

func rampNote(ramp float64) string {
	switch {
	case ramp > 8:
		return "fitness is rising quickly (over 8 points a week); a common overuse-risk range"
	case ramp > 5:
		return "fitness is rising at an assertive but usually sustainable rate"
	case ramp < -5:
		return "fitness is falling noticeably"
	default:
		return ""
	}
}

func (s *Server) registerLoadTools() {
	logging.Debug("Registering tool", "name", "get_fitness_form")
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "get_fitness_form",
		Description: `Estimate training fitness, fatigue, and form (CTL / ATL / TSB) from synced activities.

Use when:
- User asks "Am I overtraining?", "How fit am I?", or "Am I fresh for a race?"
- User wants to see how fitness has built up or faded over recent months
- User wants to know whether their training ramp is too aggressive

Parameters:
- days (integer): Window to report, 14-365. Default: 90.
- type (string): Count only one activity type (Run, Ride, ...). Default: all.

Returns: current fitness (CTL, 42-day weighted average of daily load), fatigue (ATL, 7-day), form (TSB = fitness - fatigue), weekly fitness change, an interpretation, weekly samples across the window, and how many activities had to be scored without heart rate.

Note: this is a heart-rate-based estimate (activity load = hours x (average HR / estimated threshold HR)^2 x 100, with threshold taken as 90% of the highest heart rate recorded). Activities without heart rate count as a moderate effort. Treat it as a trend indicator, not coaching or medical advice.

Example: {"days": 90, "type": "Run"}`,
		Annotations: &mcp.ToolAnnotations{
			Title:           "Get Fitness and Form",
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			OpenWorldHint:   ptr(false),
			DestructiveHint: ptr(false),
		},
	}, s.getFitnessForm)
}

const formMethod = "Daily load = sum over activities of hours x (avg HR / threshold HR)^2 x 100; fitness and fatigue are exponentially weighted averages (42 and 7 days); form = fitness - fatigue."

func (s *Server) getFitnessForm(ctx context.Context, req *mcp.CallToolRequest, input GetFitnessFormInput) (*mcp.CallToolResult, FitnessFormOutput, error) {
	return s.fitnessFormAt(ctx, input, time.Now())
}

func (s *Server) fitnessFormAt(ctx context.Context, input GetFitnessFormInput, now time.Time) (*mcp.CallToolResult, FitnessFormOutput, error) {
	logging.Info("MCP tool call", "tool", "get_fitness_form", "days", input.Days, "type", input.Type)

	q, ok := s.queries.(LoadQuerier)
	if !ok {
		return nil, FitnessFormOutput{}, NewInternalError("load queries are not available")
	}
	days := input.Days
	if days == 0 {
		days = 90
	}
	if days < 14 {
		days = 14
	}
	if days > 365 {
		days = 365
	}
	now = now.UTC().Truncate(24 * time.Hour)
	from := now.AddDate(0, 0, -(days + warmupDays))

	rows, err := q.GetLoadInputs(ctx, db.GetLoadInputsParams{
		Type:        sql.NullString{String: input.Type, Valid: input.Type != ""},
		StartDate:   sql.NullTime{Time: from, Valid: true},
		StartDate_2: sql.NullTime{Time: now.AddDate(0, 0, 1), Valid: true},
	})
	if err != nil {
		return nil, FitnessFormOutput{}, fmt.Errorf("querying load inputs: %w", err)
	}
	out := FitnessFormOutput{Method: formMethod}
	if len(rows) == 0 {
		out.Message = "no activities in this window; use health to check whether data has been synced"
		return nil, out, nil
	}
	maxHR, err := q.GetMaxHeartrate(ctx)
	if err != nil {
		return nil, FitnessFormOutput{}, fmt.Errorf("querying max heart rate: %w", err)
	}
	threshold := maxHR * thresholdFraction
	if threshold > 0 {
		out.ThresholdHR = math.Round(threshold)
	}

	daily := map[dayKey]float64{}
	first := now
	for _, r := range rows {
		if !r.StartDate.Valid || !r.MovingTime.Valid {
			continue
		}
		var avgHR float64
		if r.AverageHeartrate.Valid {
			avgHR = r.AverageHeartrate.Float64
		}
		score, estimated := activityLoad(r.MovingTime.Int64, avgHR, threshold)
		daily[dayOf(r.StartDate.Time)] += score
		out.Activities++
		if estimated {
			out.ActivitiesNoHR++
		}
		if r.StartDate.Time.Before(first) {
			first = r.StartDate.Time
		}
	}

	cur, ramp, peak, weekly := computeForm(daily, first, now, days)
	round := func(v float64) float64 { return math.Round(v*10) / 10 }
	out.Date = cur.Date
	out.Fitness, out.Fatigue, out.Form = round(cur.Fitness), round(cur.Fatigue), round(cur.Form)
	out.RampPerWeek, out.PeakFitness = round(ramp), round(peak)
	out.Status = formStatus(cur.Form)
	out.RampNote = rampNote(ramp)
	for _, p := range weekly {
		out.Weekly = append(out.Weekly, FormPoint{Date: p.Date, Load: round(p.Load), Fitness: round(p.Fitness), Fatigue: round(p.Fatigue), Form: round(p.Form)})
	}
	return nil, out, nil
}
