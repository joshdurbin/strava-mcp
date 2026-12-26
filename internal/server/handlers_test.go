package server

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fnQuerier satisfies Querier by embedding it (nil: any method a test did not
// stub panics, flagging an unintended query) and lets each test supply only
// the calls its handler makes.
type fnQuerier struct {
	Querier
	activity         func(id int64) (db.Activity, error)
	latest           func() (db.Activity, error)
	fastest          func() (db.Activity, error)
	fastestByType    func(sql.NullString) (db.Activity, error)
	longestDistance  func() (db.Activity, error)
	periodStats      func(db.GetPeriodStatsParams) (db.GetPeriodStatsRow, error)
	periodStatsType  func(db.GetPeriodStatsByTypeParams) (db.GetPeriodStatsByTypeRow, error)
	weeklyVolume     func() ([]db.GetWeeklyVolumeRow, error)
	weeklyVolumeType func(db.GetWeeklyVolumeByTypeParams) ([]db.GetWeeklyVolumeByTypeRow, error)
}

func (f fnQuerier) GetActivity(_ context.Context, id int64) (db.Activity, error) {
	return f.activity(id)
}
func (f fnQuerier) GetLatestActivity(context.Context) (db.Activity, error)  { return f.latest() }
func (f fnQuerier) GetFastestActivity(context.Context) (db.Activity, error) { return f.fastest() }
func (f fnQuerier) GetFastestActivityByType(_ context.Context, t sql.NullString) (db.Activity, error) {
	return f.fastestByType(t)
}
func (f fnQuerier) GetLongestDistanceActivity(context.Context) (db.Activity, error) {
	return f.longestDistance()
}
func (f fnQuerier) GetPeriodStats(_ context.Context, p db.GetPeriodStatsParams) (db.GetPeriodStatsRow, error) {
	return f.periodStats(p)
}
func (f fnQuerier) GetPeriodStatsByType(_ context.Context, p db.GetPeriodStatsByTypeParams) (db.GetPeriodStatsByTypeRow, error) {
	return f.periodStatsType(p)
}
func (f fnQuerier) GetWeeklyVolume(_ context.Context, _ db.GetWeeklyVolumeParams) ([]db.GetWeeklyVolumeRow, error) {
	return f.weeklyVolume()
}
func (f fnQuerier) GetWeeklyVolumeByType(_ context.Context, p db.GetWeeklyVolumeByTypeParams) ([]db.GetWeeklyVolumeByTypeRow, error) {
	return f.weeklyVolumeType(p)
}

func sampleActivity() db.Activity {
	return db.Activity{
		ID:           42,
		Name:         "Morning Run",
		Type:         sql.NullString{String: "Run", Valid: true},
		StartDate:    sql.NullTime{Time: time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC), Valid: true},
		Distance:     sql.NullFloat64{Float64: 10000, Valid: true},
		MovingTime:   sql.NullInt64{Int64: 3000, Valid: true},
		AverageSpeed: sql.NullFloat64{Float64: 3.33, Valid: true},
	}
}

var errBoom = errors.New("boom")

// --- get_personal_records ---

func TestPersonalRecords_AllCategoriesFilteredByType(t *testing.T) {
	var gotType sql.NullString
	q := fnQuerier{
		fastestByType: func(tp sql.NullString) (db.Activity, error) { gotType = tp; return sampleActivity(), nil },
	}
	_, out, err := (&Server{queries: q}).getPersonalRecords(context.Background(), nil,
		GetPersonalRecordsInput{Type: "Run", Categories: []string{"fastest"}})
	require.NoError(t, err)
	require.Len(t, out.Records, 1)
	assert.Equal(t, "fastest", out.Records[0].Category)
	assert.Equal(t, int64(42), out.Records[0].Activity.ID)
	assert.NotEmpty(t, out.Records[0].RecordValue)
	assert.Equal(t, sql.NullString{String: "Run", Valid: true}, gotType)
}

func TestPersonalRecords_NoRowsAndErrorsYieldNoRecords(t *testing.T) {
	for name, err := range map[string]error{"no rows": sql.ErrNoRows, "query error": errBoom} {
		t.Run(name, func(t *testing.T) {
			q := fnQuerier{fastest: func() (db.Activity, error) { return db.Activity{}, err }}
			_, out, gotErr := (&Server{queries: q}).getPersonalRecords(context.Background(), nil,
				GetPersonalRecordsInput{Categories: []string{"fastest"}})
			require.NoError(t, gotErr)
			assert.Empty(t, out.Records)
		})
	}
}

// --- analyze_progress ---

func TestAnalyzeProgress_Improving(t *testing.T) {
	calls := 0
	q := fnQuerier{periodStats: func(db.GetPeriodStatsParams) (db.GetPeriodStatsRow, error) {
		calls++
		speed := 3.0
		if calls == 1 { // current period is faster than the previous one
			speed = 3.6
		}
		return db.GetPeriodStatsRow{ActivityCount: 10, TotalDistance: 50000.0, TotalMovingTime: int64(15000), AvgSpeed: speed}, nil
	}}
	_, out, err := (&Server{queries: q}).analyzeProgress(context.Background(), nil, AnalyzeProgressInput{})
	require.NoError(t, err)
	assert.Equal(t, "pace", out.Metric)
	assert.Equal(t, "last_90_days", out.Timeframe)
	assert.Equal(t, "improving", out.Trend)
	assert.Greater(t, out.ChangePercent, 0.0)
}

func TestAnalyzeProgress_ByTypeAndError(t *testing.T) {
	var gotType sql.NullString
	q := fnQuerier{periodStatsType: func(p db.GetPeriodStatsByTypeParams) (db.GetPeriodStatsByTypeRow, error) {
		gotType = p.Type
		return db.GetPeriodStatsByTypeRow{}, errBoom
	}}
	_, _, err := (&Server{queries: q}).analyzeProgress(context.Background(), nil, AnalyzeProgressInput{Type: "Ride"})
	require.ErrorIs(t, err, errBoom)
	assert.Equal(t, "Ride", gotType.String)
}

// --- check_training_load ---

func TestCheckTrainingLoad(t *testing.T) {
	q := fnQuerier{weeklyVolume: func() ([]db.GetWeeklyVolumeRow, error) {
		return []db.GetWeeklyVolumeRow{
			{Week: "2026-W51", ActivityCount: 4, TotalDistance: 40000.0, TotalDuration: int64(14400), TotalCalories: 2000.0, TotalElevation: 300.0},
			{Week: "2026-W50", ActivityCount: 3, TotalDistance: 30000.0, TotalDuration: int64(10800), TotalCalories: 1500.0, TotalElevation: 200.0},
		}, nil
	}}
	_, out, err := (&Server{queries: q}).checkTrainingLoad(context.Background(), nil, CheckTrainingLoadInput{Weeks: 99})
	require.NoError(t, err)
	assert.Len(t, out.RecentWeeks, 2)
}

func TestCheckTrainingLoad_NoDataAndError(t *testing.T) {
	empty := fnQuerier{weeklyVolume: func() ([]db.GetWeeklyVolumeRow, error) { return nil, nil }}
	_, _, err := (&Server{queries: empty}).checkTrainingLoad(context.Background(), nil, CheckTrainingLoadInput{})
	require.NoError(t, err)

	var gotType sql.NullString
	failing := fnQuerier{weeklyVolumeType: func(p db.GetWeeklyVolumeByTypeParams) ([]db.GetWeeklyVolumeByTypeRow, error) {
		gotType = p.Type
		return nil, errBoom
	}}
	_, _, err = (&Server{queries: failing}).checkTrainingLoad(context.Background(), nil, CheckTrainingLoadInput{Type: "Run"})
	require.ErrorIs(t, err, errBoom)
	assert.Equal(t, "Run", gotType.String)
}

// --- resources ---

func readReq(uri string) *mcp.ReadResourceRequest {
	return &mcp.ReadResourceRequest{Params: &mcp.ReadResourceParams{URI: uri}}
}

func TestReadLatestActivity(t *testing.T) {
	ok := fnQuerier{latest: func() (db.Activity, error) { return sampleActivity(), nil }}
	res, err := (&Server{queries: ok}).readLatestActivity(context.Background(), readReq("strava://activities/latest"))
	require.NoError(t, err)
	require.Len(t, res.Contents, 1)
	assert.Contains(t, res.Contents[0].Text, "Morning Run")

	none := fnQuerier{latest: func() (db.Activity, error) { return db.Activity{}, sql.ErrNoRows }}
	res, err = (&Server{queries: none}).readLatestActivity(context.Background(), readReq("strava://activities/latest"))
	require.NoError(t, err)
	assert.Contains(t, res.Contents[0].Text, "No activities found")

	bad := fnQuerier{latest: func() (db.Activity, error) { return db.Activity{}, errBoom }}
	_, err = (&Server{queries: bad}).readLatestActivity(context.Background(), readReq("strava://activities/latest"))
	require.Error(t, err)
}

func TestReadActivityByID(t *testing.T) {
	var gotID int64
	q := fnQuerier{activity: func(id int64) (db.Activity, error) { gotID = id; return sampleActivity(), nil }}
	res, err := (&Server{queries: q}).readActivityByID(context.Background(), readReq("strava://activities/42"))
	require.NoError(t, err)
	assert.Equal(t, int64(42), gotID)
	assert.Contains(t, res.Contents[0].Text, "Morning Run")

	_, err = (&Server{queries: q}).readActivityByID(context.Background(), readReq("strava://activities/not-a-number"))
	require.Error(t, err)

	missing := fnQuerier{activity: func(int64) (db.Activity, error) { return db.Activity{}, sql.ErrNoRows }}
	res, err = (&Server{queries: missing}).readActivityByID(context.Background(), readReq("strava://activities/7"))
	require.NoError(t, err)
	assert.Contains(t, res.Contents[0].Text, "not found")

	bad := fnQuerier{activity: func(int64) (db.Activity, error) { return db.Activity{}, errBoom }}
	_, err = (&Server{queries: bad}).readActivityByID(context.Background(), readReq("strava://activities/7"))
	require.Error(t, err)
}

// --- prompts ---

func promptReq(args map[string]string) *mcp.GetPromptRequest {
	return &mcp.GetPromptRequest{Params: &mcp.GetPromptParams{Arguments: args}}
}

func promptText(t *testing.T, res *mcp.GetPromptResult, err error) string {
	t.Helper()
	require.NoError(t, err)
	require.Len(t, res.Messages, 1)
	text, ok := res.Messages[0].Content.(*mcp.TextContent)
	require.True(t, ok)
	return text.Text
}

func TestPrompts_UseArgumentsAndDefaults(t *testing.T) {
	s := &Server{}
	ctx := context.Background()

	res, err := s.weeklyReviewPrompt(ctx, promptReq(nil))
	assert.Contains(t, promptText(t, res, err), "current")
	res, err = s.weeklyReviewPrompt(ctx, promptReq(map[string]string{"week": "last"}))
	assert.Contains(t, promptText(t, res, err), `week="last"`)

	res, err = s.progressCheckPrompt(ctx, promptReq(nil))
	text := promptText(t, res, err)
	assert.Contains(t, text, "pace")
	assert.Contains(t, text, "last_90_days")
	res, err = s.progressCheckPrompt(ctx, promptReq(map[string]string{"metric": "distance", "timeframe": "last_year"}))
	text = promptText(t, res, err)
	assert.Contains(t, text, "distance")
	assert.Contains(t, text, "last_year")

	res, err = s.zoneAnalysisPrompt(ctx, promptReq(nil))
	assert.NotEmpty(t, promptText(t, res, err))
	res, err = s.prCheckPrompt(ctx, promptReq(nil))
	assert.NotEmpty(t, promptText(t, res, err))
}
