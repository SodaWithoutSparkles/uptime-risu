package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// openClockDB opens a fresh database at a path with a specific clock.
func openClockDBAt(t *testing.T, path string, clk clock.Clock) *DB {
	t.Helper()
	db, err := OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("OpenWithClock(%s): %v", path, err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return db
}

// apply stores one transition and returns its ID (the SSE event ID, §6.6).
func apply(t *testing.T, db *DB, kind model.ResourceKind, id string, from, to model.State, at time.Time, gen int64) int64 {
	t.Helper()
	got, err := db.ApplyTransition(context.Background(), model.Transition{
		ResourceKind:     kind,
		ResourceID:       id,
		FromState:        from,
		ToState:          to,
		At:               at,
		ConfigGeneration: gen,
		Cause:            model.CauseCheck,
	})
	if err != nil {
		t.Fatalf("ApplyTransition(%s %s %s->%s): %v", kind, id, from, to, err)
	}
	return got
}

// intervals returns every state_intervals row of one resource, oldest first.
func intervals(t *testing.T, db *DB, kind model.ResourceKind, id string) []model.Interval {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT state, start_at, end_at, config_generation
		   FROM state_intervals
		  WHERE resource_kind = ? AND resource_id = ?
		  ORDER BY start_at, id`, string(kind), id)
	if err != nil {
		t.Fatalf("query state_intervals: %v", err)
	}
	defer rows.Close()

	var out []model.Interval
	for rows.Next() {
		var (
			state   string
			startAt string
			endAt   sql.NullString
			gen     int64
		)
		if err := rows.Scan(&state, &startAt, &endAt, &gen); err != nil {
			t.Fatalf("scan state_intervals: %v", err)
		}
		iv := model.Interval{
			ResourceKind:     kind,
			ResourceID:       id,
			State:            model.State(state),
			ConfigGeneration: gen,
		}
		if iv.StartAt, err = ParseTime(startAt); err != nil {
			t.Fatalf("parse start_at: %v", err)
		}
		if endAt.Valid {
			if iv.EndAt, err = ParseTime(endAt.String); err != nil {
				t.Fatalf("parse end_at: %v", err)
			}
		}
		out = append(out, iv)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate state_intervals: %v", err)
	}
	return out
}

// snapshot returns the snapshot, failing the test on error.
func snapshot(t *testing.T, db *DB) []ResourceState {
	t.Helper()
	states, err := db.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return states
}

// 1. A transition and the interval changes it implies commit together: a
// failure anywhere in the transaction leaves neither behind (§8.1). The failure
// is forced *after* the transitions INSERT, so the INSERT really is rolled
// back rather than never having run.
func TestApplyTransitionAtomicityRollback(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	apply(t, db, model.KindMonitor, "api", "", model.StateUp, t0, 1)

	// The interval INSERT is the last write ApplyTransition performs, so a
	// trigger that refuses it fails the transaction after the transition row
	// and the interval close have already been executed.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`CREATE TRIGGER force_interval_failure BEFORE INSERT ON state_intervals
			 BEGIN SELECT RAISE(ABORT, 'forced interval failure'); END`)
		return err
	}); err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}

	if _, err := db.ApplyTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		FromState:    model.StateUp,
		ToState:      model.StateDown,
		At:           t1,
		Cause:        model.CauseCheck,
	}); err == nil {
		t.Fatal("ApplyTransition succeeded while the interval INSERT was forced to fail")
	} else if !strings.Contains(err.Error(), "forced interval failure") {
		t.Fatalf("ApplyTransition failed for the wrong reason: %v", err)
	}

	if n := countRows(t, db, "transitions"); n != 1 {
		t.Errorf("transitions rows = %d, want 1: the failed transaction's transition row survived", n)
	}
	got := intervals(t, db, model.KindMonitor, "api")
	if len(got) != 1 {
		t.Fatalf("state_intervals rows = %d, want 1", len(got))
	}
	if got[0].State != model.StateUp {
		t.Errorf("interval state = %s, want UP (the new interval leaked)", got[0].State)
	}
	if !got[0].EndAt.IsZero() {
		t.Errorf("interval end_at = %v, want open: the close leaked out of the failed transaction", got[0].EndAt)
	}

	// Prove the failure above was the forced one: with the trigger gone, the
	// same transition succeeds and produces exactly the rows it owed.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP TRIGGER force_interval_failure`)
		return err
	}); err != nil {
		t.Fatalf("drop failure trigger: %v", err)
	}
	apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, t1, 1)
	if n := countRows(t, db, "transitions"); n != 2 {
		t.Errorf("transitions rows after retry = %d, want 2", n)
	}
	if got = intervals(t, db, model.KindMonitor, "api"); len(got) != 2 {
		t.Fatalf("state_intervals rows after retry = %d, want 2", len(got))
	}
}

// 2. Interval bookkeeping across UP -> DOWN -> UP: exactly one open interval,
// every closed one ending exactly where the next begins, and no row written
// with a clock reading (§8.1).
func TestApplyTransitionIntervalBookkeeping(t *testing.T) {
	db := openTempDB(t)
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(30 * time.Second)
	t2 := t1.Add(90 * time.Second)

	id0 := apply(t, db, model.KindMonitor, "api", "", model.StateUp, t0, 3)
	id1 := apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, t1, 4)
	id2 := apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, t2, 5)
	if !(id0 < id1 && id1 < id2) {
		t.Errorf("transition ids = %d, %d, %d: not strictly increasing", id0, id1, id2)
	}

	got := intervals(t, db, model.KindMonitor, "api")
	want := []model.Interval{
		{State: model.StateUp, StartAt: t0, EndAt: t1, ConfigGeneration: 3},
		{State: model.StateDown, StartAt: t1, EndAt: t2, ConfigGeneration: 4},
		{State: model.StateUp, StartAt: t2, ConfigGeneration: 5},
	}
	if len(got) != len(want) {
		t.Fatalf("interval count = %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].State != want[i].State {
			t.Errorf("interval %d state = %s, want %s", i, got[i].State, want[i].State)
		}
		if !got[i].StartAt.Equal(want[i].StartAt) {
			t.Errorf("interval %d start_at = %s, want %s", i, got[i].StartAt, want[i].StartAt)
		}
		if !got[i].EndAt.Equal(want[i].EndAt) {
			t.Errorf("interval %d end_at = %s, want %s", i, got[i].EndAt, want[i].EndAt)
		}
		// An interval carries the generation under which it was opened; closing
		// it is not an observation and must not restamp it (§6.6).
		if got[i].ConfigGeneration != want[i].ConfigGeneration {
			t.Errorf("interval %d config_generation = %d, want %d",
				i, got[i].ConfigGeneration, want[i].ConfigGeneration)
		}
	}

	// No overlap and no gap: each boundary is shared, not duplicated or jumped.
	for i := 1; i < len(got); i++ {
		if !got[i-1].EndAt.Equal(got[i].StartAt) {
			t.Errorf("boundary %d: previous end_at %s != next start_at %s (gap or overlap)",
				i, got[i-1].EndAt, got[i].StartAt)
		}
	}
	if !got[2].EndAt.IsZero() {
		t.Errorf("last interval end_at = %v, want open", got[2].EndAt)
	}

	openCount := countWhere(t, db, model.KindMonitor, "api", `end_at IS NULL`)
	if openCount != 1 {
		t.Errorf("open intervals = %d, want exactly 1", openCount)
	}
}

// 3. First observation: no interval to close, so one opens and nothing else.
func TestApplyTransitionFirstObservation(t *testing.T) {
	db := openTempDB(t)
	// Sub-second precision must not reach the database: the boundary is the
	// observation second, truncated, never rounded up (§10.1).
	at := time.Date(2026, 10, 18, 12, 0, 0, 750_000_000, time.UTC)
	sec := at.Truncate(time.Second)

	apply(t, db, model.KindMonitor, "api", "", model.StateUp, at, 7)

	got := intervals(t, db, model.KindMonitor, "api")
	if len(got) != 1 {
		t.Fatalf("interval count = %d, want 1", len(got))
	}
	if got[0].State != model.StateUp || !got[0].StartAt.Equal(sec) || !got[0].EndAt.IsZero() {
		t.Errorf("first interval = %+v, want UP from %s, open", got[0], sec)
	}

	// The transition row stores the same truncated form, and from_state is NULL
	// rather than an empty string: there is no previous state (§6.6).
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT from_state, to_state, at FROM transitions`)
	if err != nil {
		t.Fatalf("query transitions: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("no transition row written")
	}
	var from, to, storedAt sql.NullString
	if err := rows.Scan(&from, &to, &storedAt); err != nil {
		t.Fatalf("scan transition: %v", err)
	}
	if from.Valid {
		t.Errorf("from_state = %q, want NULL for a first observation", from.String)
	}
	if to.String != string(model.StateUp) {
		t.Errorf("to_state = %q, want UP", to.String)
	}
	if storedAt.String != FormatTime(at) {
		t.Errorf("at = %q, want %q", storedAt.String, FormatTime(at))
	}
}

// 4. The returned ID is the transitions row id and stays monotonic across a
// retention delete that empties the table and across a restart (D14, §6.6).
func TestApplyTransitionIDMonotonicAcrossRetentionAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	ctx := context.Background()
	at := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	db := openClockDBAt(t, path, clock.NewFake(at))
	first := apply(t, db, model.KindMonitor, "api", "", model.StateUp, at, 1)

	var rowID int64
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT id FROM transitions WHERE resource_id = 'api'`).Scan(&rowID); err != nil {
		t.Fatalf("read transition id: %v", err)
	}
	if first != rowID {
		t.Errorf("ApplyTransition returned %d, stored row id is %d", first, rowID)
	}

	// Retention empties the transitions table (§8.2).
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM transitions`)
		return err
	}); err != nil {
		t.Fatalf("delete all transitions: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db = openClockDBAt(t, path, clock.NewFake(at.Add(time.Hour)))
	second := apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, at.Add(time.Hour), 2)
	if second <= first {
		t.Errorf("event ID after retention and restart = %d, want > %d", second, first)
	}
}

// 5. RecordCheck writes hot history and changes no state (§3.2, §8.2): only a
// transition does that.
func TestRecordCheckWritesResultOnly(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	apply(t, db, model.KindMonitor, "api", "", model.StateUp, t0, 1)
	before := snapshot(t, db)
	intervalsBefore := intervals(t, db, model.KindMonitor, "api")
	transitionsBefore := countRows(t, db, "transitions")

	err := db.RecordCheck(ctx, CheckResult{
		MonitorID: "api",
		At:        t0.Add(500 * time.Millisecond),
		LatencyMS: 12,
		Class:     model.ResultOK,
		OK:        true,
	})
	if err != nil {
		t.Fatalf("RecordCheck: %v", err)
	}
	if err := db.RecordCheck(ctx, CheckResult{
		MonitorID: "api",
		At:        t1,
		LatencyMS: 3001,
		Class:     model.ResultTimeout,
		OK:        false,
		Err:       "context deadline exceeded",
		Metadata:  `{"status":200}`,
	}); err != nil {
		t.Fatalf("RecordCheck: %v", err)
	}

	if n := countRows(t, db, "results"); n != 2 {
		t.Errorf("results rows = %d, want 2", n)
	}
	if n := countRows(t, db, "transitions"); n != transitionsBefore {
		t.Errorf("transitions rows = %d, want %d: RecordCheck changed state", n, transitionsBefore)
	}
	if got := intervals(t, db, model.KindMonitor, "api"); !reflect.DeepEqual(got, intervalsBefore) {
		t.Errorf("state_intervals changed after RecordCheck:\n got %+v\nwant %+v", got, intervalsBefore)
	}
	after := snapshot(t, db)
	if len(after) != 1 {
		t.Fatalf("Snapshot rows = %d, want 1", len(after))
	}
	// The result fields are joined for convenience; the state fields are what
	// RecordCheck must leave alone (§3.2, §5.4.6 invariant 2).
	if after[0].ResultClass != model.ResultTimeout || !after[0].LastCheckAt.Equal(t1) ||
		after[0].LatencyMS != 3001 || after[0].Error != "context deadline exceeded" {
		t.Errorf("snapshot did not pick up the last result: %+v", after[0])
	}
	stateOnly := after[0]
	stateOnly.ResultClass, stateOnly.LastCheckAt, stateOnly.LatencyMS, stateOnly.Error =
		"", time.Time{}, 0, ""
	if len(before) != 1 || !reflect.DeepEqual(stateOnly, before[0]) {
		t.Errorf("Snapshot state changed after RecordCheck:\n got %+v\nwant %+v", stateOnly, before)
	}

	// The stored row carries the canonical timestamp and no invented values.
	var (
		atStored  string
		class     string
		ok        int64
		latencyMS int64
		errText   sql.NullString
		metadata  sql.NullString
	)
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT at, result_class, ok, latency_ms, error, metadata
		   FROM results WHERE result_class = ?`, string(model.ResultTimeout)).Scan(
		&atStored, &class, &ok, &latencyMS, &errText, &metadata); err != nil {
		t.Fatalf("read result row: %v", err)
	}
	if atStored != FormatTime(t1) {
		t.Errorf("results.at = %q, want %q", atStored, FormatTime(t1))
	}
	if class != string(model.ResultTimeout) || ok != 0 || latencyMS != 3001 {
		t.Errorf("result row = (%s, %d, %d), want (timeout, 0, 3001)", class, ok, latencyMS)
	}
	if errText.String != "context deadline exceeded" {
		t.Errorf("results.error = %q", errText.String)
	}
	if metadata.String != `{"status":200}` {
		t.Errorf("results.metadata = %q", metadata.String)
	}

	// An empty diagnostic and absent metadata are NULL, not "" (§5.4.3).
	var nullErr, nullMeta sql.NullString
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT error, metadata FROM results WHERE result_class = 'ok'`).Scan(&nullErr, &nullMeta); err != nil {
		t.Fatalf("read ok result row: %v", err)
	}
	if nullErr.Valid || nullMeta.Valid {
		t.Errorf("empty error/metadata stored as %v/%v, want NULL", nullErr, nullMeta)
	}

	// Rows without an owner or a class are programming errors, not history.
	if err := db.RecordCheck(ctx, CheckResult{At: t1, Class: model.ResultOK}); err == nil {
		t.Error("RecordCheck accepted an empty monitor id")
	}
	if err := db.RecordCheck(ctx, CheckResult{MonitorID: "api", At: t1}); err == nil {
		t.Error("RecordCheck accepted an empty result class")
	}
}

// 6. Snapshot joins the open interval with the monitor's last result, keeps
// groups, orders deterministically, and reports a never-checked resource
// without inventing a result (§10.2, §8.2).
func TestSnapshotMonitorsAndGroups(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	apply(t, db, model.KindGroup, "frontend", "", model.StateDegraded, t0, 3)
	apply(t, db, model.KindMonitor, "api", "", model.StateUp, t0, 3)
	// A resource whose results were pruned, or that has never been checked:
	// an interval exists, no result does (§8.2).
	apply(t, db, model.KindMonitor, "web", "", model.StateUnknown, t0, 3)

	for _, r := range []CheckResult{
		{MonitorID: "api", At: t0, LatencyMS: 10, Class: model.ResultOK, OK: true},
		{MonitorID: "api", At: t1, LatencyMS: 12, Class: model.ResultTimeout, Err: "boom"},
	} {
		if err := db.RecordCheck(ctx, r); err != nil {
			t.Fatalf("RecordCheck: %v", err)
		}
	}

	got := snapshot(t, db)
	want := []ResourceState{
		{
			ResourceKind: model.KindGroup, ResourceID: "frontend",
			State: model.StateDegraded, ConfigGeneration: 3, IntervalStartAt: t0,
		},
		{
			ResourceKind: model.KindMonitor, ResourceID: "api",
			State: model.StateUp, ResultClass: model.ResultTimeout,
			LastCheckAt: t1, LatencyMS: 12, Error: "boom",
			ConfigGeneration: 3, IntervalStartAt: t0,
		},
		{
			ResourceKind: model.KindMonitor, ResourceID: "web",
			State: model.StateUnknown, ConfigGeneration: 3, IntervalStartAt: t0,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Snapshot =\n got %+v\nwant %+v", got, want)
	}

	// Only the open interval is current: the closed one disappears from the
	// snapshot while the transition log keeps it (§8.1).
	apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, t1.Add(time.Minute), 4)
	after := snapshot(t, db)
	if len(after) != len(want) {
		t.Fatalf("Snapshot rows after transition = %d, want %d", len(after), len(want))
	}
	api := after[1]
	if api.State != model.StateDown {
		t.Errorf("api state = %s, want DOWN", api.State)
	}
	if !api.IntervalStartAt.Equal(t1.Add(time.Minute)) {
		t.Errorf("api interval_start_at = %s, want the transition's at", api.IntervalStartAt)
	}
	// The last result is unchanged by a transition: state and diagnostics are
	// separate (§5.4.3).
	if api.ResultClass != model.ResultTimeout || !api.LastCheckAt.Equal(t1) {
		t.Errorf("api diagnostics changed by a transition: %+v", api)
	}
	if api.ConfigGeneration != 4 {
		t.Errorf("api config_generation = %d, want 4", api.ConfigGeneration)
	}
}

// 9. The global configuration generation counter round-trips and survives a
// restart (§6.6).
func TestSetConfigGenerationRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	ctx := context.Background()

	db := openClockDBAt(t, path, clock.Real())
	if gen, err := db.ConfigGeneration(ctx); err != nil || gen != 0 {
		t.Fatalf("fresh ConfigGeneration = %d (%v), want 0", gen, err)
	}
	for _, gen := range []int64{1, 7, 4096} {
		if err := db.SetConfigGeneration(ctx, gen); err != nil {
			t.Fatalf("SetConfigGeneration(%d): %v", gen, err)
		}
		if got, err := db.ConfigGeneration(ctx); err != nil || got != gen {
			t.Fatalf("ConfigGeneration = %d (%v), want %d", got, err, gen)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db = openClockDBAt(t, path, clock.Real())
	if gen, err := db.ConfigGeneration(ctx); err != nil || gen != 4096 {
		t.Fatalf("ConfigGeneration after reopen = %d (%v), want 4096", gen, err)
	}
}

// 8. The clock seam (D23): the store stamps what the injected clock says, not
// what the machine clock says.
func TestOpenWithClockStampsMigrationTime(t *testing.T) {
	ctx := context.Background()
	pinned := time.Date(2000, 1, 2, 3, 4, 5, 999_000_000, time.UTC)

	path := filepath.Join(t.TempDir(), "bound.db")
	db := openClockDBAt(t, path, clock.NewFake(pinned))
	var appliedAt string
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = 1`).Scan(&appliedAt); err != nil {
		t.Fatalf("read applied_at: %v", err)
	}
	if appliedAt != FormatTime(pinned) {
		t.Errorf("applied_at = %q, want %q (the injected clock's reading, truncated)", appliedAt, FormatTime(pinned))
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// A fake clock on a second database stamps its own value, so the timestamp
	// really follows the clock and is not a constant.
	other := time.Date(1999, 12, 31, 23, 59, 59, 0, time.UTC)
	otherPath := filepath.Join(t.TempDir(), "other.db")
	db2 := openClockDBAt(t, otherPath, clock.NewFake(other))
	if err := db2.ReadDB().QueryRowContext(ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = 1`).Scan(&appliedAt); err != nil {
		t.Fatalf("read applied_at: %v", err)
	}
	if appliedAt != FormatTime(other) {
		t.Errorf("applied_at = %q, want %q", appliedAt, FormatTime(other))
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Open uses the real clock: its stamp is the machine's, seconds old at most.
	realPath := filepath.Join(t.TempDir(), "real.db")
	db3, err := Open(realPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db3.Close()
	if err := db3.ReadDB().QueryRowContext(ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = 1`).Scan(&appliedAt); err != nil {
		t.Fatalf("read applied_at: %v", err)
	}
	stamped, err := ParseTime(appliedAt)
	if err != nil {
		t.Fatalf("ParseTime(applied_at): %v", err)
	}
	if stamped.Before(time.Now().UTC().Add(-time.Minute)) {
		t.Errorf("Open stamped applied_at = %s, which is not a real-clock reading", appliedAt)
	}

	// A nil clock is refused rather than panicking on the first write.
	if _, err := OpenWithClock(filepath.Join(t.TempDir(), "nil.db"), nil); err == nil {
		t.Error("OpenWithClock accepted a nil clock")
	}
}

func countWhere(t *testing.T, db *DB, kind model.ResourceKind, id, where string) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM state_intervals
		  WHERE resource_kind = ? AND resource_id = ? AND `+where,
		string(kind), id).Scan(&n); err != nil {
		t.Fatalf("count intervals where %s: %v", where, err)
	}
	return n
}
