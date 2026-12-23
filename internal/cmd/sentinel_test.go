package cmd

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joshdurbin/strava-mcp/internal/db"
	"github.com/joshdurbin/strava-mcp/internal/store"

	_ "github.com/jackc/pgx/v5/stdlib"
	modsqlite "modernc.org/sqlite"
)

// Query sentinel comparison (PLAN.md §2.3).
//
// For a baseline SQLite snapshot and the same data imported into Postgres,
// run EVERY read query from sql/queries.sql on both engines with identical
// arguments and diff the results row-for-row. Gated behind two environment
// variables; skipped otherwise:
//
//	STRAVA_MCP_SENTINEL_SQLITE       path to a baseline SQLite snapshot (copied,
//	                                 never mutated in place)
//	STRAVA_MCP_TEST_DATABASE_URL     Postgres URL for the scratch target
//	                                 (migrations applied automatically)
//
// or: make test-sentinel.
//
// Design notes / baseline quirks this harness accounts for:
//
//  1. The baseline snapshot stores timestamps in Go's time.Time.String()
//     format ("2006-01-02 15:04:05 +0000 UTC"). SQLite's strftime()/date
//     functions CANNOT parse that format (they return NULL), which is the
//     documented baseline quirk behind the empty weekly buckets in the golden
//     contract. The harness therefore normalizes the throwaway SQLite copy to
//     canonical RFC3339 text before comparing, so engines are compared on
//     query semantics rather than storage-format artifacts. The import to
//     Postgres parses the same values into real timestamptz columns, so both
//     sides see identical instants.
//
//     Normalization alone is not enough: modernc binds time.Time query
//     parameters as text in that same legacy time.String() format (verified
//     empirically), so comparisons against RFC3339-normalized storage silently
//     drop rows (e.g. "2024-12-31T19:58:26Z" > "2024-12-31 23:59:59 +0000 UTC"
//     as text because 'T' > ' '). The original system worked only because the
//     storage and bind formats happened to match. All SQLite-side handles in
//     this test therefore go through openISOSQLite, which re-binds time.Time
//     arguments as RFC3339Nano strings so parameter and storage formats agree.
//
//  2. Week/month buckets are the core §2.1/§2.3 concern: SQLite's native
//     strftime('%Y-W%W'/'%Y-%m') vs the Postgres shim. With normalized data
//     both engines bucket identically, and the year-boundary fixtures below
//     (2023-12-31 … 2026-01-01) pin the %W semantics end-to-end through the
//     real queries.
//
//  3. Float results (SUM/AVG over DOUBLE PRECISION/REAL) may differ in the
//     last bits because engines aggregate in different row orders; floats are
//     compared at 9 significant digits — far beyond cross-engine summation
//     noise but below genuine divergence. Integers and text are exact.
//     Cross-engine numeric representations (e.g. Postgres numeric scanned
//     into interface{} as a string vs SQLite int64) are normalized to one
//     canonical numeric form.
//
//  4. Row order: queries with deterministic ORDER BY are compared in order;
//     if only the order of tied rows differs the query still passes (with a
//     log note), because tie order is not guaranteed across engines.

const (
	envSentinelSQLite  = "STRAVA_MCP_SENTINEL_SQLITE"
	envTestDatabaseURL = "STRAVA_MCP_TEST_DATABASE_URL"
)

// writeQueries are excluded: they mutate state and their fidelity is covered
// by the importer and the golden contract, not the read-path sentinel.
var writeQueries = map[string]bool{
	"CreateActivity":                   true,
	"CreateActivityZone":               true,
	"CreateZoneBucket":                 true,
	"DeleteAuthConfig":                 true,
	"DeleteZoneBucketsForActivityZone": true,
	"SaveAuthConfig":                   true,
	"UpdateTokens":                     true,
}

// ---------------------------------------------------------------------------
// ISO-bound SQLite driver (test-only)
// ---------------------------------------------------------------------------
//
// modernc serializes time.Time driver arguments as text in Go's
// time.Time.String() format ("2006-01-02 15:04:05.999999999 -0700 MST").
// Against the harness's RFC3339-normalized storage that format breaks both
// date functions (strftime returns NULL) and comparisons ('T' > ' ' flips
// text ordering). openISOSQLite wraps the modernc driver and re-binds every
// time.Time argument as an RFC3339Nano UTC string, matching the storage
// format so SQLite compares parameters and columns as identical ISO text.

const isoDriverName = "sqlite-iso-sentinel"

var isoDriverOnce sync.Once

func openISOSQLite(path string) (*sql.DB, error) {
	isoDriverOnce.Do(func() {
		sql.Register(isoDriverName, isoDriver{inner: &modsqlite.Driver{}})
	})
	return sql.Open(isoDriverName, path)
}

type isoDriver struct{ inner driver.Driver }

func (d isoDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &isoConn{Conn: c}, nil
}

type isoConn struct{ driver.Conn }

func (c *isoConn) Prepare(query string) (driver.Stmt, error) {
	s, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &isoStmt{Stmt: s}, nil
}

type isoStmt struct{ driver.Stmt }

func (s *isoStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.Stmt.Exec(isoArgs(args))
}

func (s *isoStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.Stmt.Query(isoArgs(args))
}

func isoArgs(args []driver.Value) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, a := range args {
		if t, ok := a.(time.Time); ok {
			out[i] = t.UTC().Format(time.RFC3339Nano)
			continue
		}
		out[i] = a
	}
	return out
}

// fixtureDates concentrate on the year-boundary / leap-day / %W-week edges
// from PLAN.md §2.3 (mirrors internal/store/weekshim_test.go fixtures).
var fixtureDates = []string{
	"2023-12-31", "2024-01-01", "2024-02-29", "2024-12-29", "2024-12-30",
	"2024-12-31", "2025-01-01", "2025-01-05", "2025-01-06", "2026-01-01",
}

var fixtureTimes = [][3]int{{0, 0, 0}, {12, 34, 56}, {23, 59, 59}}

// sampleIDs are discovered from the (identical) data before queries run.
type sampleIDs struct {
	activityID     int64 // first activity by id
	zoneActivityID int64 // activity that has zones with buckets
	zoneID         int64 // an activity_zones row that has buckets
	zoneType       string
}

var (
	errType      = reflect.TypeOf((*error)(nil)).Elem()
	timeType     = reflect.TypeOf(time.Time{})
	nullStringTy = reflect.TypeOf(sql.NullString{})
	nullInt64Ty  = reflect.TypeOf(sql.NullInt64{})
	nullFloatTy  = reflect.TypeOf(sql.NullFloat64{})
	nullTimeTy   = reflect.TypeOf(sql.NullTime{})
)

func TestQuerySentinel(t *testing.T) {
	sqlitePath := os.Getenv(envSentinelSQLite)
	pgURL := os.Getenv(envTestDatabaseURL)
	if sqlitePath == "" || pgURL == "" {
		t.Skipf("set %s and %s (or run: make test-sentinel)", envSentinelSQLite, envTestDatabaseURL)
	}
	if _, err := os.Stat(sqlitePath); err != nil {
		t.Fatalf("baseline snapshot %s: %v", sqlitePath, err)
	}
	// store.Open resolves migrations via repo-relative paths.
	if err := os.Chdir("../.."); err != nil {
		t.Fatalf("chdir to repo root: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// ---- 1. Copy the baseline snapshot; never mutate the original. ----
	workDir := t.TempDir()
	copyPath := filepath.Join(workDir, "sentinel.db")
	copySQLiteFile(t, sqlitePath, copyPath)

	// ---- 2. Normalize legacy timestamp text + insert fixtures. ----
	normCounts := normalizeTimestamps(t, ctx, copyPath)
	fixtureCount := insertFixtures(t, ctx, copyPath)
	t.Logf("normalized %d timestamp columns across tables; inserted %d fixture activities", normCounts, fixtureCount)

	// ---- 3. Import into Postgres (same code path as the migration job). ----
	pgStore, err := store.Open(ctx, store.Config{
		Driver:      store.DriverPostgres,
		DatabaseURL: pgURL,
		Migrations:  true,
	})
	if err != nil {
		t.Fatalf("opening postgres: %v", err)
	}
	defer pgStore.SQL.Close()
	truncateForImport(t, ctx, pgStore.SQL)
	if err := migrateSQLiteToPostgres(ctx, copyPath, pgURL); err != nil {
		t.Fatalf("importing sqlite -> postgres: %v", err)
	}

	// ---- 4. Open both query handles. ----
	sqliteDB, err := openISOSQLite(copyPath)
	if err != nil {
		t.Fatalf("opening sqlite copy: %v", err)
	}
	sqliteDB.SetMaxOpenConns(1)
	defer sqliteDB.Close()
	sq := db.New(sqliteDB)
	pq := pgStore.Queries

	ids := discoverSampleIDs(t, ctx, sqliteDB)
	t.Logf("sample ids: %+v", ids)

	// ---- 5. Run every read query on both engines and diff. ----
	qType := reflect.TypeOf((*db.Queries)(nil))
	sqVal := reflect.ValueOf(sq)
	pqVal := reflect.ValueOf(pq)

	ran := 0
	for i := 0; i < qType.NumMethod(); i++ {
		m := qType.Method(i)
		name := m.Name
		if writeQueries[name] {
			continue
		}
		// Method types on *Queries include the receiver at In(0); query
		// methods take context.Context at In(1). Anything else (e.g. WithTx)
		// is not a query.
		if m.Type.NumIn() < 2 || !m.Type.In(1).Implements(reflect.TypeOf((*context.Context)(nil)).Elem()) {
			continue
		}
		ran++

		for _, variant := range []string{"nulls", "populated"} {
			t.Run(name+"/"+variant, func(t *testing.T) {
				args := buildArgs(t, name, m.Type, variant, ids)
				sqRes := sqVal.Method(i).Call(args)
				pqRes := pqVal.Method(i).Call(args)
				compareCalls(t, name+"/"+variant, sqRes, pqRes)
			})
		}
	}
	t.Logf("compared %d read queries × 2 parameter variants across engines", ran)
}

// ---------------------------------------------------------------------------
// Setup helpers
// ---------------------------------------------------------------------------

func copySQLiteFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("opening source snapshot: %v", err)
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatalf("creating copy: %v", err)
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		t.Fatalf("copying snapshot: %v", err)
	}
}

// normalizeTimestamps rewrites every DATETIME column in the SQLite copy into
// canonical RFC3339 text (the format modernc writes for bound time.Time
// values), parsing the legacy "2006-01-02 15:04:05 +0000 UTC" format that
// SQLite date functions cannot read. Returns the number of rewritten columns.
func normalizeTimestamps(t *testing.T, ctx context.Context, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("opening sqlite copy for normalization: %v", err)
	}
	defer db.Close()

	targets := []struct {
		table string
		cols  []string
	}{
		{"activities", []string{"start_date", "start_date_local", "created_at", "updated_at"}},
		{"activity_zones", []string{"created_at"}},
		{"auth_config", []string{"created_at", "updated_at"}},
	}

	rewritten := 0
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin normalize tx: %v", err)
	}
	for _, tgt := range targets {
		colList := "id, " + strings.Join(tgt.cols, ", ")
		rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s", colList, tgt.table))
		if err != nil {
			t.Fatalf("reading %s: %v", tgt.table, err)
		}
		type row struct {
			id   int64
			vals []sql.NullTime
		}
		var batch []row
		for rows.Next() {
			dest := []any{new(int64)}
			vals := make([]sql.NullTime, len(tgt.cols))
			for i := range vals {
				dest = append(dest, &vals[i])
			}
			r := row{}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				t.Fatalf("scanning %s: %v", tgt.table, err)
			}
			r.id = *(dest[0].(*int64))
			r.vals = vals
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("rows %s: %v", tgt.table, err)
		}
		rows.Close()

		setList := strings.Join(func() []string {
			out := make([]string, len(tgt.cols))
			for i, c := range tgt.cols {
				out[i] = c + " = ?"
			}
			return out
		}(), ", ")
		stmt := fmt.Sprintf("UPDATE %s SET %s WHERE id = ?", tgt.table, setList)
		for _, r := range batch {
			args := make([]any, 0, len(r.vals)+1)
			for _, v := range r.vals {
				if v.Valid {
					// Bind as ISO text explicitly: modernc would otherwise
					// re-store time.Time arguments in its unparseable legacy
					// time.String() format, defeating the normalization.
					args = append(args, v.Time.UTC().Format(time.RFC3339Nano))
					rewritten++
				} else {
					args = append(args, nil)
				}
			}
			args = append(args, r.id)
			if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
				t.Fatalf("normalizing %s id %d: %v", tgt.table, r.id, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit normalize: %v", err)
	}
	return rewritten
}

// insertFixtures adds year-boundary activities (PLAN.md §2.3) through the
// same generated CreateActivity query the production sync path uses, so the
// fixtures exercise the real binding behavior.
func insertFixtures(t *testing.T, ctx context.Context, path string) int {
	t.Helper()
	// ISO-bound driver: fixtures must land in the same RFC3339 storage format
	// the normalization pass writes, not modernc's legacy time.String() form.
	h, err := openISOSQLite(path)
	if err != nil {
		t.Fatalf("opening sqlite copy for fixtures: %v", err)
	}
	defer h.Close()
	h.SetMaxOpenConns(1)
	q := db.New(h)

	types := []string{"Ride", "Run"}
	n := 0
	id := int64(900001)
	for _, d := range fixtureDates {
		day, err := time.Parse("2006-01-02", d)
		if err != nil {
			t.Fatalf("fixture date %q: %v", d, err)
		}
		for _, ft := range fixtureTimes {
			start := day.Add(time.Duration(ft[0])*time.Hour + time.Duration(ft[1])*time.Minute + time.Duration(ft[2])*time.Second)
			err := q.CreateActivity(ctx, db.CreateActivityParams{
				ID:                 id,
				Name:               fmt.Sprintf("sentinel-fixture-%d", id),
				Distance:           sql.NullFloat64{Float64: 1 + float64(n)/1000, Valid: true},
				MovingTime:         sql.NullInt64{Int64: 600 + int64(n), Valid: true},
				ElapsedTime:        sql.NullInt64{Int64: 700 + int64(n), Valid: true},
				TotalElevationGain: sql.NullFloat64{Float64: float64(n % 50), Valid: true},
				Type:               sql.NullString{String: types[n%len(types)], Valid: true},
				SportType:          sql.NullString{String: types[n%len(types)], Valid: true},
				StartDate:          sql.NullTime{Time: start.UTC(), Valid: true},
				StartDateLocal:     sql.NullTime{Time: start.Add(-5 * time.Hour).UTC(), Valid: true},
				Timezone:           sql.NullString{String: "America/New_York", Valid: true},
				AverageSpeed:       sql.NullFloat64{Float64: 3 + float64(n%10)/10, Valid: true},
				MaxSpeed:           sql.NullFloat64{Float64: 8 + float64(n%5), Valid: true},
				AverageCadence:     sql.NullFloat64{Float64: 80 + float64(n%20), Valid: true},
				AverageHeartrate:   sql.NullFloat64{Float64: 120 + float64(n%40), Valid: true},
				MaxHeartrate:       sql.NullFloat64{Float64: 150 + float64(n%30), Valid: true},
				Calories:           sql.NullFloat64{Float64: 10 + float64(n), Valid: true},
			})
			if err != nil {
				t.Fatalf("inserting fixture %d: %v", id, err)
			}
			n++
			id++
		}
	}

	// NULL type/distance row: exercises the ($n IS NULL OR col = $n) branches.
	if err := q.CreateActivity(ctx, db.CreateActivityParams{
		ID:        900500,
		Name:      "sentinel-fixture-nulltype",
		StartDate: sql.NullTime{Time: time.Date(2024, 7, 4, 12, 0, 0, 0, time.UTC), Valid: true},
	}); err != nil {
		t.Fatalf("inserting null-type fixture: %v", err)
	}
	// Sub-second precision row.
	if err := q.CreateActivity(ctx, db.CreateActivityParams{
		ID:        900501,
		Name:      "sentinel-fixture-fractional",
		Type:      sql.NullString{String: "Ride", Valid: true},
		StartDate: sql.NullTime{Time: time.Date(2024, 6, 15, 10, 20, 30, 500000000, time.UTC), Valid: true},
	}); err != nil {
		t.Fatalf("inserting fractional fixture: %v", err)
	}
	// start_date_local on a different calendar day than start_date: bucketing
	// must key off start_date on both engines.
	if err := q.CreateActivity(ctx, db.CreateActivityParams{
		ID:             900502,
		Name:           "sentinel-fixture-localday",
		Type:           sql.NullString{String: "Run", Valid: true},
		StartDate:      sql.NullTime{Time: time.Date(2024, 1, 1, 4, 0, 0, 0, time.UTC), Valid: true},
		StartDateLocal: sql.NullTime{Time: time.Date(2023, 12, 31, 23, 0, 0, 0, time.UTC), Valid: true},
		Timezone:       sql.NullString{String: "America/New_York", Valid: true},
	}); err != nil {
		t.Fatalf("inserting local-day fixture: %v", err)
	}
	return n + 3
}

func truncateForImport(t *testing.T, ctx context.Context, sqlDB *sql.DB) {
	t.Helper()
	for _, stmt := range []string{
		`DELETE FROM zone_buckets`,
		`DELETE FROM activity_zones`,
		`DELETE FROM activities`,
		`DELETE FROM auth_config`,
	} {
		if _, err := sqlDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("truncating for import (%q): %v", stmt, err)
		}
	}
}

func discoverSampleIDs(t *testing.T, ctx context.Context, dbh *sql.DB) sampleIDs {
	t.Helper()
	var ids sampleIDs
	if err := dbh.QueryRowContext(ctx, `SELECT id FROM activities ORDER BY id LIMIT 1`).Scan(&ids.activityID); err != nil {
		t.Fatalf("discovering activity id: %v", err)
	}
	row := dbh.QueryRowContext(ctx, `
		SELECT az.activity_id, az.zone_type, az.id
		FROM activity_zones az
		JOIN zone_buckets zb ON zb.activity_zone_id = az.id
		ORDER BY az.id LIMIT 1`)
	if err := row.Scan(&ids.zoneActivityID, &ids.zoneType, &ids.zoneID); err != nil {
		t.Fatalf("discovering zone ids: %v", err)
	}
	return ids
}

// ---------------------------------------------------------------------------
// Argument construction
// ---------------------------------------------------------------------------

var (
	rangeStart = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	rangeEnd   = time.Date(2024, 12, 31, 23, 59, 59, 0, time.UTC)
)

// buildArgs builds the call arguments for method type mt under the given
// variant. "nulls" passes zero/NULL values (exercises the $n IS NULL branch
// and Postgres parameter type inference); "populated" passes meaningful
// values drawn from the data.
func buildArgs(t *testing.T, method string, mt reflect.Type, variant string, ids sampleIDs) []reflect.Value {
	t.Helper()
	ctx := context.Background()
	args := []reflect.Value{reflect.ValueOf(ctx)}
	// mt comes from reflect.Type.Method and includes the receiver at In(0)
	// and the context at In(1); query parameters start at In(2). The bound
	// method value (Value.Method(i)) takes only ctx + query parameters.
	for i := 2; i < mt.NumIn(); i++ {
		pt := mt.In(i)
		if variant == "nulls" {
			args = append(args, reflect.New(pt).Elem())
			continue
		}
		args = append(args, populateArg(t, pt, bareParamName(method), ids))
	}
	return args
}

// bareParamName maps bare (non-struct) parameters of a method to the sample
// id populateArg should use, because reflect does not expose parameter names.
func bareParamName(method string) string {
	switch method {
	case "GetActivity":
		return "ID"
	case "GetActivityZones":
		return "ActivityID"
	case "GetZoneBuckets":
		return "ActivityZoneID"
	}
	return ""
}

func populateArg(t *testing.T, pt reflect.Type, fieldName string, ids sampleIDs) reflect.Value {
	t.Helper()
	switch pt {
	case nullStringTy:
		return reflect.ValueOf(sql.NullString{String: populatedString(fieldName), Valid: true})
	case nullTimeTy:
		return reflect.ValueOf(sql.NullTime{Time: populatedTime(fieldName), Valid: true})
	case nullInt64Ty:
		return reflect.ValueOf(sql.NullInt64{Int64: 1700000000, Valid: true})
	case nullFloatTy:
		return reflect.ValueOf(sql.NullFloat64{Float64: 42.5, Valid: true})
	case timeType:
		return reflect.ValueOf(populatedTime(fieldName))
	}
	switch pt.Kind() {
	case reflect.Struct:
		out := reflect.New(pt).Elem()
		for f := 0; f < out.NumField(); f++ {
			field := out.Field(f)
			field.Set(populateArg(t, field.Type(), out.Type().Field(f).Name, ids))
		}
		return out
	case reflect.String:
		return reflect.ValueOf(populatedString(fieldName))
	case reflect.Int32:
		// LIMIT: large enough to include every row so engine tie-ordering
		// cannot change the returned SET, only its order.
		return reflect.ValueOf(int32(10000))
	case reflect.Int64:
		switch fieldName {
		case "ActivityZoneID":
			return reflect.ValueOf(ids.zoneID)
		case "ActivityID":
			return reflect.ValueOf(ids.zoneActivityID)
		case "ID", "Id", "id":
			return reflect.ValueOf(ids.activityID)
		}
		return reflect.ValueOf(int64(1))
	case reflect.Interface:
		// Safety net: sqlc currently types every search filter parameter
		// (Type/StartDate/StartDate_2), so this branch should not fire for
		// known queries. Treat interface params as string filters.
		return reflect.ValueOf(populatedString(fieldName))
	default:
		t.Fatalf("unhandled parameter type %s (field %q)", pt, fieldName)
		return reflect.Value{}
	}
}

func populatedString(fieldName string) string {
	switch fieldName {
	case "ZoneType":
		return "heartrate"
	}
	// Default: the bare type_ parameters and the search Column1 filter.
	// "Ride" is the most common baseline type (2,645 of 5,506 rows).
	return "Ride"
}

func populatedTime(fieldName string) time.Time {
	switch fieldName {
	case "StartDate_2", "EndDate", "End":
		return rangeEnd
	}
	return rangeStart
}

// ---------------------------------------------------------------------------
// Result comparison
// ---------------------------------------------------------------------------

type callResult struct {
	errClass string // "", "NOROWS", or "ERR"
	errMsg   string
	rows     []string // non-nil when the primary result is a slice
	scalar   string   // normalized non-slice result
	isRows   bool
}

func compareCalls(t *testing.T, label string, sqRes, pqRes []reflect.Value) {
	t.Helper()
	sq := classify(sqRes)
	pg := classify(pqRes)

	if sq.errClass != pg.errClass {
		t.Fatalf("%s: error class mismatch: sqlite=%q(%s) postgres=%q(%s)",
			label, sq.errClass, firstLine(sq.errMsg), pg.errClass, firstLine(pg.errMsg))
	}
	if sq.errClass != "" {
		return // both failed the same way (e.g. sql.ErrNoRows); nothing to diff
	}

	if sq.isRows != pg.isRows {
		t.Fatalf("%s: shape mismatch: sqlite rows=%v postgres rows=%v", label, sq.isRows, pg.isRows)
	}
	if !sq.isRows {
		if sq.scalar != pg.scalar {
			t.Errorf("%s: result mismatch:\n  sqlite:   %s\n  postgres: %s", label, sq.scalar, pg.scalar)
		}
		return
	}

	if len(sq.rows) != len(pg.rows) {
		t.Errorf("%s: row count mismatch: sqlite=%d postgres=%d", label, len(sq.rows), len(pg.rows))
		diffRows(t, label, sq.rows, pg.rows)
		return
	}
	ordered := true
	for i := range sq.rows {
		if sq.rows[i] != pg.rows[i] {
			ordered = false
			break
		}
	}
	if ordered {
		return
	}
	// Tie-order differences are not engine bugs; only multiset differences fail.
	sqSorted, pgSorted := append([]string(nil), sq.rows...), append([]string(nil), pg.rows...)
	sort.Strings(sqSorted)
	sort.Strings(pgSorted)
	same := true
	for i := range sqSorted {
		if sqSorted[i] != pgSorted[i] {
			same = false
			break
		}
	}
	if same {
		t.Logf("%s: row order differs but content matches (tie ordering)", label)
		return
	}
	t.Errorf("%s: row content mismatch (%d rows)", label, len(sq.rows))
	diffRows(t, label, sq.rows, pg.rows)
}

func diffRows(t *testing.T, label string, sq, pg []string) {
	t.Helper()
	shown := 0
	n := len(sq)
	if len(pg) > n {
		n = len(pg)
	}
	for i := 0; i < n && shown < 5; i++ {
		a, b := "<missing>", "<missing>"
		if i < len(sq) {
			a = sq[i]
		}
		if i < len(pg) {
			b = pg[i]
		}
		if a != b {
			t.Errorf("%s: row %d:\n  sqlite:   %s\n  postgres: %s", label, i, truncate(a), truncate(b))
			shown++
		}
	}
}

func classify(res []reflect.Value) callResult {
	out := callResult{}
	n := len(res)
	if last := res[n-1]; last.Type() == errType {
		if e, _ := last.Interface().(error); e != nil {
			out.errMsg = e.Error()
			if errors.Is(e, sql.ErrNoRows) {
				out.errClass = "NOROWS"
			} else {
				out.errClass = "ERR"
			}
		}
		n--
	}
	if n == 0 {
		return out
	}
	v := res[0]
	if v.Kind() == reflect.Slice {
		out.isRows = true
		out.rows = make([]string, v.Len())
		for i := 0; i < v.Len(); i++ {
			out.rows[i] = normValue(v.Index(i))
		}
		return out
	}
	out.scalar = normValue(v)
	return out
}

var numericRe = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)

// normValue renders any query-result value as a canonical string comparable
// across engines: times in UTC RFC3339, NULLs distinct, numbers canonicalized
// (Postgres numeric may arrive as string, SQLite as int64/float64), floats
// rounded to 6 decimal places to absorb aggregation-order noise.
func normValue(v reflect.Value) string {
	if !v.IsValid() {
		return "NULL"
	}
	switch v.Type() {
	case timeType:
		return v.Interface().(time.Time).UTC().Format(time.RFC3339Nano)
	case nullTimeTy:
		nt := v.Interface().(sql.NullTime)
		if !nt.Valid {
			return "NULL"
		}
		return nt.Time.UTC().Format(time.RFC3339Nano)
	case nullStringTy:
		ns := v.Interface().(sql.NullString)
		if !ns.Valid {
			return "NULL"
		}
		return canonicalNumeric(ns.String, ns.String)
	case nullInt64Ty:
		ni := v.Interface().(sql.NullInt64)
		if !ni.Valid {
			return "NULL"
		}
		return strconv.FormatInt(ni.Int64, 10)
	case nullFloatTy:
		nf := v.Interface().(sql.NullFloat64)
		if !nf.Valid {
			return "NULL"
		}
		return canonicalFloat(nf.Float64)
	}

	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return "NULL"
		}
		return normValue(v.Elem())
	case reflect.Ptr:
		if v.IsNil() {
			return "NULL"
		}
		return normValue(v.Elem())
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return string(v.Bytes())
		}
		parts := make([]string, v.Len())
		for i := 0; i < v.Len(); i++ {
			parts[i] = normValue(v.Index(i))
		}
		return "[" + strings.Join(parts, ",") + "]"
	case reflect.Struct:
		parts := make([]string, 0, v.NumField())
		for f := 0; f < v.NumField(); f++ {
			parts = append(parts, normValue(v.Field(f)))
		}
		return strings.Join(parts, "|")
	case reflect.String:
		s := v.String()
		return canonicalNumeric(s, s)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10)
	case reflect.Float32, reflect.Float64:
		return canonicalFloat(v.Float())
	case reflect.Bool:
		return strconv.FormatBool(v.Bool())
	default:
		return fmt.Sprint(v.Interface())
	}
}

// canonicalNumeric renders s, or — when s parses as a number — the same
// canonical numeric form, so Postgres numeric-as-string equals SQLite's
// int64/float64 for the same value.
func canonicalNumeric(s, fallback string) string {
	if numericRe.MatchString(s) {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return canonicalFloat(f)
		}
	}
	return fallback
}

func canonicalFloat(f float64) string {
	if f == 0 {
		return "0"
	}
	// 9 significant digits: far beyond cross-engine summation-order noise
	// (~1e-12 relative for 5.5k-row aggregates) but below genuine divergence.
	return strconv.FormatFloat(f, 'g', 9, 64)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func truncate(s string) string {
	const max = 300
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
