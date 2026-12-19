package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/history"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

var base = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)

func at(d time.Duration) time.Time { return base.Add(d) }

func openStore(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "risu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return db
}

func apply(t *testing.T, db *store.DB, kind model.ResourceKind, id string, from, to model.State, when time.Time) {
	t.Helper()
	if _, err := db.ApplyTransition(context.Background(), model.Transition{
		ResourceKind: kind,
		ResourceID:   id,
		FromState:    from,
		ToState:      to,
		At:           when,
		Cause:        model.CauseCheck,
	}); err != nil {
		t.Fatalf("ApplyTransition(%s %s at %s): %v", kind, id, when, err)
	}
}

func observe(t *testing.T, db *store.DB, monitorID string, when time.Time) {
	t.Helper()
	if err := db.RecordCheck(context.Background(), store.CheckResult{
		MonitorID: monitorID,
		At:        when,
		Class:     model.ResultOK,
		OK:        true,
	}); err != nil {
		t.Fatalf("RecordCheck(%s at %s): %v", monitorID, when, err)
	}
}

func countRows(t *testing.T, db *store.DB, table string) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// rollupSnapshot reads every warm row into a comparable form: a rerun must leave
// exactly the same set and values.
func rollupSnapshot(t *testing.T, db *store.DB) map[string]store.Rollup {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(), `
		SELECT resource_kind, resource_id, bucket_start, bucket_seconds,
		       up_seconds, down_seconds, unknown_seconds, max_gap_seconds, observations
		  FROM rollups`)
	if err != nil {
		t.Fatalf("read rollups: %v", err)
	}
	defer rows.Close()

	out := map[string]store.Rollup{}
	for rows.Next() {
		var (
			r  store.Rollup
			ks string
			bs string
		)
		if err := rows.Scan(&ks, &r.ResourceID, &bs, &r.BucketSeconds, &r.UpSeconds,
			&r.DownSeconds, &r.UnknownSeconds, &r.MaxGapSeconds, &r.Observations); err != nil {
			t.Fatalf("scan rollup: %v", err)
		}
		r.ResourceKind = model.ResourceKind(ks)
		if r.BucketStart, err = store.ParseTime(bs); err != nil {
			t.Fatalf("parse bucket start: %v", err)
		}
		out[ks+"\x00"+r.ResourceID+"\x00"+bs] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate rollups: %v", err)
	}
	return out
}

func fixedPolicy(p Policy) func() Policy { return func() Policy { return p } }

// seedHistory installs one monitor and one group with a state anchor before the
// warm window, a change inside each of its two buckets, and (for the monitor)
// check results as observations.
func seedHistory(t *testing.T, db *store.DB) {
	t.Helper()
	ctx := context.Background()

	// Monitor api: UP from well before the window, DOWN at 4h30, UP at 5h30.
	apply(t, db, model.KindMonitor, "api", "", model.StateUp, at(3*time.Hour))
	apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, at(4*time.Hour+30*time.Minute))
	apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, at(5*time.Hour+30*time.Minute))
	for _, d := range []time.Duration{4*time.Hour + 10*time.Minute, 4*time.Hour + 40*time.Minute,
		5*time.Hour + 10*time.Minute, 5*time.Hour + 40*time.Minute} {
		observe(t, db, "api", at(d))
	}

	// Group core: UP from before the window, DOWN at 5h15. Its observations are
	// its transition instants, not results.
	apply(t, db, model.KindGroup, "core", "", model.StateUp, at(3*time.Hour))
	apply(t, db, model.KindGroup, "core", model.StateUp, model.StateDown, at(5*time.Hour+15*time.Minute))

	if err := ctx.Err(); err != nil {
		t.Fatalf("seeding: %v", err)
	}
}

// TestFirstCycleSeedsWatermarkOnly pins the warm-tier start: a fresh database
// claims the two most recent closed buckets and rolls nothing, so the tier never
// pretends to cover a retained window it never observed.
func TestFirstCycleSeedsWatermarkOnly(t *testing.T) {
	db := openStore(t)
	seedHistory(t, db)

	clk := clock.NewFake(at(6 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{Bucket: time.Hour}), nil)

	rep, err := r.Cycle(context.Background())
	if err != nil {
		t.Fatalf("first Cycle: %v", err)
	}
	if n := countRows(t, db, "rollups"); n != 0 {
		t.Fatalf("first cycle wrote %d rollup rows, want 0", n)
	}
	if rep.Resources != 0 || rep.Rollups != 0 {
		t.Errorf("first cycle report = %+v, want no work", rep)
	}

	wm, ok, err := db.RollupWatermark(context.Background())
	if err != nil {
		t.Fatalf("RollupWatermark: %v", err)
	}
	want := at(4 * time.Hour)
	if !ok || !wm.Equal(want) {
		t.Fatalf("watermark after first cycle = (%s, %v), want (%s, true)", wm, ok, want)
	}
	if !rep.Watermark.Equal(want) {
		t.Errorf("report watermark = %s, want %s", rep.Watermark, want)
	}
}

// TestCycleMatchesHistory rolls two closed buckets and checks every column
// against history.FromTransitions for both a monitor and a group. A rollup that
// disagreed with the availability query would be a second, silently different
// answer to the same question (§8.3).
func TestCycleMatchesHistory(t *testing.T) {
	db := openStore(t)
	seedHistory(t, db)
	ctx := context.Background()

	clk := clock.NewFake(at(6 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{Bucket: time.Hour}), nil)

	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("seed Cycle: %v", err)
	}
	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("rollup Cycle: %v", err)
	}
	if rep.Rollups != 4 {
		t.Fatalf("second cycle wrote %d rollups, want 4: %+v", rep.Rollups, rep)
	}
	// With no late-commit window the watermark lags the rolled window by one
	// bucket (5h..6h) so the next cycle can repair a late commit in it.
	if !rep.Watermark.Equal(at(5 * time.Hour)) {
		t.Errorf("watermark after catch-up = %s, want 5h", rep.Watermark)
	}

	for _, ref := range []model.ResourceRef{
		{Kind: model.KindMonitor, ID: "api"},
		{Kind: model.KindGroup, ID: "core"},
	} {
		for i := 4; i < 6; i++ {
			from, to := at(time.Duration(i)*time.Hour), at(time.Duration(i+1)*time.Hour)
			assertBucketMatchesHistory(t, db, ref, from, to)
		}
	}
}

// assertBucketMatchesHistory reconstructs one bucket with the public history
// API and compares it with the stored warm row.
func assertBucketMatchesHistory(t *testing.T, db *store.DB, ref model.ResourceRef, from, to time.Time) {
	t.Helper()
	ctx := context.Background()

	got, err := db.Rollups(ctx, ref.Kind, ref.ID, from, to, 10)
	if err != nil {
		t.Fatalf("Rollups(%s %s %s): %v", ref.Kind, ref.ID, from, err)
	}
	if len(got) != 1 {
		t.Fatalf("Rollups(%s %s %s..%s) = %d rows, want 1", ref.Kind, ref.ID, from, to, len(got))
	}
	row := got[0]

	prev, err := db.LastTransitionBefore(ctx, ref.Kind, ref.ID, from)
	if err != nil {
		t.Fatalf("LastTransitionBefore: %v", err)
	}
	rows, err := db.TransitionsBetween(ctx, ref.Kind, ref.ID, from, to, 100)
	if err != nil {
		t.Fatalf("TransitionsBetween: %v", err)
	}

	var obs []time.Time
	if ref.Kind == model.KindMonitor {
		all, err := db.ObservationsBetween(ctx, ref.ID, from, to, 1000)
		if err != nil {
			t.Fatalf("ObservationsBetween: %v", err)
		}
		for _, o := range all {
			if o.Before(to) { // warm buckets are half-open; history is inclusive
				obs = append(obs, o)
			}
		}
	} else {
		for _, tr := range rows {
			if !tr.At.Before(from) && tr.At.Before(to) {
				obs = append(obs, tr.At)
			}
		}
	}

	sum := history.FromTransitions(prev, rows, obs, history.Window{From: from, To: to})
	width := int64(to.Sub(from) / time.Second)
	var up int64
	if sum.Availability != nil {
		up = int64(math.Round(*sum.Availability * float64(sum.CoveredSeconds)))
	}
	wantUp, wantDown := up, sum.CoveredSeconds-up
	wantUnknown := width - sum.CoveredSeconds
	wantObs := int64(len(obs))

	if row.UpSeconds != wantUp || row.DownSeconds != wantDown || row.UnknownSeconds != wantUnknown {
		t.Errorf("%s %s bucket %s: up/down/unknown = %d/%d/%d, history says %d/%d/%d",
			ref.Kind, ref.ID, row.BucketStart, row.UpSeconds, row.DownSeconds,
			row.UnknownSeconds, wantUp, wantDown, wantUnknown)
	}
	if row.MaxGapSeconds != sum.MaxObservationGapSeconds {
		t.Errorf("%s %s bucket %s: max_gap = %d, history says %d",
			ref.Kind, ref.ID, row.BucketStart, row.MaxGapSeconds, sum.MaxObservationGapSeconds)
	}
	if row.Observations != wantObs {
		t.Errorf("%s %s bucket %s: observations = %d, want %d",
			ref.Kind, ref.ID, row.BucketStart, row.Observations, wantObs)
	}
}

// TestCycleRerunIsIdempotent rewinds the catch-up point and rolls the same
// window again: an interrupted catch-up must converge, not duplicate or drift.
func TestCycleRerunIsIdempotent(t *testing.T) {
	db := openStore(t)
	seedHistory(t, db)
	ctx := context.Background()

	clk := clock.NewFake(at(6 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{Bucket: time.Hour}), nil)
	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("seed Cycle: %v", err)
	}
	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("first rollup Cycle: %v", err)
	}
	before := rollupSnapshot(t, db)
	if len(before) != 4 {
		t.Fatalf("snapshot has %d rows, want 4", len(before))
	}

	if err := db.SetRollupWatermark(ctx, at(4*time.Hour)); err != nil {
		t.Fatalf("rewind watermark: %v", err)
	}
	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("rerun Cycle: %v", err)
	}

	after := rollupSnapshot(t, db)
	if len(after) != len(before) {
		t.Fatalf("rows after rerun = %d, want %d", len(after), len(before))
	}
	for key, want := range before {
		got, ok := after[key]
		if !ok {
			t.Errorf("row %q disappeared on rerun", key)
			continue
		}
		if got != want {
			t.Errorf("row %q = %+v, want unchanged %+v", key, got, want)
		}
	}
}

// TestLateCommitRepairsLaggingBucket: a check that started inside a bucket can
// commit after the cycle read it. With no late-commit window the watermark keeps
// one bucket of lag, so the next cycle re-rolls that bucket and repairs the
// stored row in place; nothing is duplicated.
func TestLateCommitRepairsLaggingBucket(t *testing.T) {
	db := openStore(t)
	seedHistory(t, db)
	ctx := context.Background()

	clk := clock.NewFake(at(6 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{Bucket: time.Hour}), nil)

	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("seed Cycle: %v", err)
	}
	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("rollup Cycle: %v", err)
	}
	// [4h,6h) was rolled, but the watermark stays at 5h: the just-rolled
	// bucket is re-rolled next cycle.
	if !rep.Watermark.Equal(at(5 * time.Hour)) {
		t.Fatalf("watermark after rollup = %s, want 5h", rep.Watermark)
	}

	before := rollupSnapshot(t, db)
	if len(before) != 4 {
		t.Fatalf("warm rows before late commit = %d, want 4", len(before))
	}
	apiLate := "monitor\x00api\x00" + store.FormatTime(at(5*time.Hour))
	was, ok := before[apiLate]
	if !ok {
		t.Fatalf("missing api 5h bucket in %+v", before)
	}

	// The transition lands in the bucket that was already rolled, simulating a
	// check whose commit lost the race with the cycle's read.
	apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown,
		at(5*time.Hour+45*time.Minute))

	rep, err = r.Cycle(ctx)
	if err != nil {
		t.Fatalf("repair Cycle: %v", err)
	}
	if rep.Rollups != 2 { // the lagging bucket of each resource
		t.Errorf("repair cycle wrote %d rollups, want 2", rep.Rollups)
	}

	after := rollupSnapshot(t, db)
	if len(after) != len(before) {
		t.Fatalf("warm rows after repair = %d, want %d (no duplicates)", len(after), len(before))
	}
	if n := countRows(t, db, "rollups"); n != 4 {
		t.Errorf("rollups table rows after repair = %d, want 4", n)
	}

	repaired, ok := after[apiLate]
	if !ok {
		t.Fatalf("api 5h bucket disappeared after repair: %+v", after)
	}
	if repaired == was {
		t.Errorf("api 5h bucket unchanged after the late commit: %+v", repaired)
	}
	if repaired.UpSeconds != 900 || repaired.DownSeconds != 2700 {
		t.Errorf("api 5h bucket = up %d down %d, want up 900 down 2700",
			repaired.UpSeconds, repaired.DownSeconds)
	}

	// Every other row is byte-for-byte what it was: the repair touched only the
	// lagging bucket, not the older history or the other resource.
	for key, want := range before {
		if key == apiLate {
			continue
		}
		if got := after[key]; got != want {
			t.Errorf("row %q = %+v, want unchanged %+v", key, got, want)
		}
	}
}

// readBucket reads one monitor's warm row for [from, to).
func readBucket(t *testing.T, db *store.DB, monitorID string, from, to time.Time) store.Rollup {
	t.Helper()
	rows, err := db.Rollups(context.Background(), model.KindMonitor, monitorID, from, to, 10)
	if err != nil {
		t.Fatalf("Rollups(%s %s..%s): %v", monitorID, from, to, err)
	}
	if len(rows) != 1 {
		t.Fatalf("Rollups(%s %s..%s) = %d rows, want 1", monitorID, from, to, len(rows))
	}
	return rows[0]
}

// TestLateCommitWindowRepairsOlderBucket: a valid check timeout can be longer
// than one bucket, so a check that started inside an already-closed bucket may
// commit its transition after the cycle read that bucket. A one-bucket lag lets
// the watermark advance past it and the stale figure is frozen forever. The lag
// therefore covers the widest check timeout: the next cycle re-rolls the older
// bucket and repairs the row in place.
func TestLateCommitWindowRepairsOlderBucket(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()

	// api is UP from before the warm window, so every bucket below has a
	// carried state instead of being skipped as unobserved.
	apply(t, db, model.KindMonitor, "api", "", model.StateUp, at(time.Minute))

	clk := clock.NewFake(at(10 * time.Minute))
	r := New(db, clk, fixedPolicy(Policy{
		Bucket:           time.Minute,
		LateCommitWindow: 90 * time.Second, // longer than one bucket
	}), nil)

	// Seed at 8m, then roll [8m, 10m): the 8m and 9m buckets are closed.
	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("seed Cycle: %v", err)
	}
	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("rollup Cycle: %v", err)
	}
	// The lag covers the 90s window (rounded up to whole buckets), not just the
	// last rolled bucket. One bucket of lag would have left it at 9m.
	if want := at(8 * time.Minute); !rep.Watermark.Equal(want) {
		t.Fatalf("watermark after rollup = %s, want %s", rep.Watermark, want)
	}
	if got := readBucket(t, db, "api", at(8*time.Minute), at(9*time.Minute)); got.UpSeconds != 60 || got.DownSeconds != 0 {
		t.Fatalf("api 8m bucket before the late commit = up %d down %d, want up 60 down 0",
			got.UpSeconds, got.DownSeconds)
	}

	// A check that started at 8m30 can run for its whole 90s timeout, so the
	// DOWN it observed at 8m30 was still not durable when the cycle above read
	// the 8m bucket: the commit lost the race with that read.
	apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, at(8*time.Minute+30*time.Second))

	// The next cycle runs a minute later; the late bucket is now one cycle old.
	clk.Advance(time.Minute)
	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("repair Cycle: %v", err)
	}

	repaired := readBucket(t, db, "api", at(8*time.Minute), at(9*time.Minute))
	if repaired.UpSeconds != 30 || repaired.DownSeconds != 30 {
		t.Fatalf("api 8m bucket after repair = up %d down %d, want up 30 down 30",
			repaired.UpSeconds, repaired.DownSeconds)
	}
}

// TestLateCommitLag pins the catch-up lag: at least one bucket, widened to the
// late-commit window in whole buckets, and bounded at 24h.
func TestLateCommitLag(t *testing.T) {
	for _, tc := range []struct {
		name           string
		bucket, window time.Duration
		want           time.Duration
	}{
		{"no window keeps one bucket", time.Hour, 0, time.Hour},
		{"window below one bucket", time.Hour, 10 * time.Minute, time.Hour},
		{"window rounds up to whole buckets", time.Minute, 90 * time.Second, 2 * time.Minute},
		{"window spans several buckets", 15 * time.Minute, time.Hour, time.Hour},
		{"window is bounded at 24h", time.Hour, 48 * time.Hour, 24 * time.Hour},
		{"bound keeps whole buckets", 7 * time.Minute, 48 * time.Hour, 1435 * time.Minute},
		{"one bucket is the floor", 30 * time.Hour, time.Hour, 30 * time.Hour},
	} {
		if got := lateCommitLag(tc.bucket, tc.window); got != tc.want {
			t.Errorf("%s: lateCommitLag(%s, %s) = %s, want %s",
				tc.name, tc.bucket, tc.window, got, tc.want)
		}
	}
}

// failingStore injects a write failure at the rollup step.
type failingStore struct {
	Store
	fail bool
}

func (f *failingStore) WriteRollups(ctx context.Context, rows []store.Rollup) error {
	if f.fail {
		return errors.New("injected rollup failure")
	}
	return f.Store.WriteRollups(ctx, rows)
}

// TestWatermarkAdvancesOnlyOnSuccess: a failed cycle must leave the catch-up
// point where it was; the next successful cycle then covers the same window.
func TestWatermarkAdvancesOnlyOnSuccess(t *testing.T) {
	db := openStore(t)
	seedHistory(t, db)
	ctx := context.Background()

	st := &failingStore{Store: db}
	clk := clock.NewFake(at(6 * time.Hour))
	r := New(st, clk, fixedPolicy(Policy{Bucket: time.Hour}), nil)

	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("seed Cycle: %v", err)
	}
	seed := at(4 * time.Hour)

	st.fail = true
	if _, err := r.Cycle(ctx); err == nil {
		t.Fatal("Cycle with failing WriteRollups succeeded, want error")
	}
	wm, ok, err := db.RollupWatermark(ctx)
	if err != nil {
		t.Fatalf("RollupWatermark: %v", err)
	}
	if !ok || !wm.Equal(seed) {
		t.Fatalf("watermark after failed cycle = (%s, %v), want (%s, true)", wm, ok, seed)
	}
	if n := countRows(t, db, "rollups"); n != 0 {
		t.Fatalf("rollups after failed cycle = %d, want 0", n)
	}

	st.fail = false
	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("recovery Cycle: %v", err)
	}
	if rep.Rollups != 4 {
		t.Errorf("recovery cycle wrote %d rollups, want 4", rep.Rollups)
	}
	wm, ok, err = db.RollupWatermark(ctx)
	if err != nil {
		t.Fatalf("RollupWatermark: %v", err)
	}
	if !ok || !wm.Equal(at(5*time.Hour)) {
		t.Errorf("watermark after recovery = (%s, %v), want (5h, true)", wm, ok)
	}
}

// TestPruneCutoffsApplied: policy periods become absolute cutoffs from the
// cycle clock; zero keeps a table forever.
func TestPruneCutoffsApplied(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()

	observe(t, db, "api", at(time.Hour))
	observe(t, db, "api", at(5*time.Hour))
	apply(t, db, model.KindMonitor, "api", "", model.StateUp, at(time.Hour))
	apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, at(2*time.Hour))
	apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, at(5*time.Hour))

	clk := clock.NewFake(at(6 * time.Hour))
	p := Policy{
		Results:   2 * time.Hour,
		Intervals: 2 * time.Hour,
		Bucket:    time.Hour,
	}
	r := New(db, clk, fixedPolicy(p), nil)

	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("Cycle: %v", err)
	}

	// Cutoff is 4h: the 1h result and the 1h-2h interval are gone; the 5h
	// result, the closed 2h-5h interval and the open interval survive.
	if got := countRows(t, db, "results"); got != 1 {
		t.Errorf("results after prune = %d, want 1", got)
	}
	if got := countRows(t, db, "state_intervals"); got != 2 {
		t.Errorf("state_intervals after prune = %d, want 2", got)
	}
	if got := countRows(t, db, "transitions"); got != 3 {
		t.Errorf("transitions after prune = %d, want 3 (retention 0 keeps forever)", got)
	}
	if rep.Pruned.Results != 1 {
		t.Errorf("report Results = %d, want 1", rep.Pruned.Results)
	}
	if rep.Pruned.Intervals != 1 {
		t.Errorf("report Intervals = %d, want 1", rep.Pruned.Intervals)
	}
	if rep.Pruned.Transitions != 0 {
		t.Errorf("report Transitions = %d, want 0", rep.Pruned.Transitions)
	}
}

// rowTimes reads one timestamp column in order, so a prune assertion can reason
// about exactly which rows survived instead of trusting a count alone.
func rowTimes(t *testing.T, db *store.DB, query string) []time.Time {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer rows.Close()

	var out []time.Time
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		ts, err := store.ParseTime(s)
		if err != nil {
			t.Fatalf("parse %q result %q: %v", query, s, err)
		}
		out = append(out, ts)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", query, err)
	}
	return out
}

// TestPrunePolicyClampsSourceCutoffs: results and transitions are rollup input,
// so their cutoffs follow the watermark back when catch-up lags retention;
// derived tables stay on the wall clock.
func TestPrunePolicyClampsSourceCutoffs(t *testing.T) {
	now := at(72 * time.Hour)
	p := Policy{
		Results:        24 * time.Hour,
		Intervals:      24 * time.Hour,
		Rollups:        24 * time.Hour,
		Transitions:    24 * time.Hour,
		Incidents:      24 * time.Hour,
		Silences:       24 * time.Hour,
		AttemptsWindow: 90 * time.Minute,
	}
	retentionCut := at(48 * time.Hour) // now - 24h
	behind := at(23 * time.Hour)

	cut := prunePolicy(p, now, behind)
	for _, c := range []struct {
		name      string
		got, want time.Time
	}{
		{"results", cut.ResultsBefore, behind},
		{"transitions", cut.TransitionsBefore, behind},
		{"intervals", cut.IntervalsBefore, retentionCut},
		{"rollups", cut.RollupsBefore, retentionCut},
		{"incidents", cut.IncidentsBefore, retentionCut},
		{"silences", cut.SilencesBefore, retentionCut},
		{"attempts", cut.AttemptsBefore, now.Add(-90 * time.Minute)},
	} {
		if !c.got.Equal(c.want) {
			t.Errorf("%s cutoff = %s, want %s", c.name, c.got, c.want)
		}
	}

	// A watermark at or ahead of the wall-clock cutoff must not extend
	// retention: the clamp only ever pulls a cutoff back.
	for _, wm := range []time.Time{retentionCut, at(60 * time.Hour)} {
		cut = prunePolicy(p, now, wm)
		if !cut.ResultsBefore.Equal(retentionCut) {
			t.Errorf("results cutoff with watermark %s = %s, want %s", wm, cut.ResultsBefore, retentionCut)
		}
		if !cut.TransitionsBefore.Equal(retentionCut) {
			t.Errorf("transitions cutoff with watermark %s = %s, want %s", wm, cut.TransitionsBefore, retentionCut)
		}
	}

	// Zero period means "keep forever" at any watermark, and a zero watermark
	// (a caller that owns no catch-up state) leaves the wall clock alone.
	if got := prunePolicy(Policy{}, now, behind); got != (store.PrunePolicy{}) {
		t.Errorf("zero policy = %+v, want zero cutoffs", got)
	}
	cut = prunePolicy(p, now, time.Time{})
	if !cut.ResultsBefore.Equal(retentionCut) || !cut.TransitionsBefore.Equal(retentionCut) {
		t.Errorf("cutoffs without a watermark = %+v, want results/transitions %s", cut, retentionCut)
	}
	// The attempt ledger is not rollup input: the watermark never clamps it, so
	// the cutoff always follows the rate-limit window.
	for _, wm := range []time.Time{behind, time.Time{}, retentionCut} {
		got := prunePolicy(p, now, wm)
		if want := now.Add(-90 * time.Minute); !got.AttemptsBefore.Equal(want) {
			t.Errorf("attempts cutoff with watermark %s = %s, want %s", wm, got.AttemptsBefore, want)
		}
	}

	// A seed-shaped watermark (cutoff - 2*bucket) is a frontier like any other:
	// earlier than the cutoff means it clamps, even though nothing has been
	// rolled from it yet.
	seed := retentionCut.Add(-2 * time.Hour)
	cut = prunePolicy(p, now, seed)
	if !cut.ResultsBefore.Equal(seed) || !cut.TransitionsBefore.Equal(seed) {
		t.Errorf("seed-watermark cutoffs = %+v, want results/transitions %s", cut, seed)
	}
}

// TestSeedCycleKeepsRollupInput: a seeding cycle owns a real frontier too. The
// seed is the start of the next cycle's roll window, so a result inside
// [seed, now) must survive the first cycle's prune — otherwise the next cycle
// would rebuild availability from rows retention already deleted. Rows older
// than the seed are never rolled and stay governed by the wall clock.
func TestSeedCycleKeepsRollupInput(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()

	// api was observed twice within the retained window; the first observation
	// predates the seed the first cycle is about to record.
	apply(t, db, model.KindMonitor, "api", "", model.StateUp, at(time.Hour))
	observe(t, db, "api", at(time.Hour))
	observe(t, db, "api", at(5*time.Hour))

	clk := clock.NewFake(at(6 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{Results: time.Second, Bucket: time.Hour}), nil)

	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("seed Cycle: %v", err)
	}

	wantSeed := at(4 * time.Hour) // cutoff 6h minus seedBuckets*bucket
	if !rep.Watermark.Equal(wantSeed) {
		t.Fatalf("watermark after seed cycle = %s, want %s", rep.Watermark, wantSeed)
	}

	// The base+1h row is older than the seed: nothing will ever roll it, so the
	// wall clock deletes it. The base+5h row is at/after the seed and is the next
	// cycle's input, so it survives.
	if got := rowTimes(t, db, `SELECT at FROM results ORDER BY at`); len(got) != 1 || !got[0].Equal(at(5*time.Hour)) {
		t.Fatalf("results after seed cycle = %v, want only %s", got, at(5*time.Hour))
	}
	if rep.Pruned.Results != 1 {
		t.Errorf("report Results = %d, want 1", rep.Pruned.Results)
	}

	// Second cycle: the stored seed is the roll start, so the preserved result
	// becomes a warm bucket instead of being lost.
	rep, err = r.Cycle(ctx)
	if err != nil {
		t.Fatalf("rollup Cycle: %v", err)
	}
	if rep.Rollups == 0 {
		t.Fatalf("cycle after seeding wrote no rollups; the preserved result was not rolled: %+v", rep)
	}
	rows, err := db.Rollups(ctx, model.KindMonitor, "api", at(5*time.Hour), at(6*time.Hour), 10)
	if err != nil {
		t.Fatalf("Rollups(api 5h..6h): %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("Rollups(api 5h..6h) = %d rows, want 1", len(rows))
	}
	if rows[0].Observations != 1 {
		t.Errorf("api 5h bucket observations = %d, want 1 (the preserved result)", rows[0].Observations)
	}
	// The second cycle's clamp is the new watermark (5h), so the just-rolled
	// input is still there for the deliberate one-bucket re-roll.
	if got := countRows(t, db, "results"); got != 1 {
		t.Errorf("results after rollup cycle = %d, want the preserved row kept", got)
	}
}

// TestPruneBoundedByRollupWatermark: when catch-up lags the retention period,
// retention must stop at the watermark. Otherwise a cycle that unrolls at most
// maxBucketsPerCycle buckets would have the hours it has not rolled yet deleted
// as "expired", losing their warm availability permanently.
func TestPruneBoundedByRollupWatermark(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()

	// The warm tier already starts at base, but a cycle at base+72h can only
	// reach base+24h, so its watermark is base+23h — hours behind the wall-clock
	// result cutoff of base+48h.
	if err := db.SetRollupState(ctx, base, time.Hour); err != nil {
		t.Fatalf("seed rollup state: %v", err)
	}
	for i := 1; i <= 40; i++ {
		observe(t, db, "api", at(time.Duration(i)*time.Hour))
	}
	apply(t, db, model.KindMonitor, "api", "", model.StateUp, at(time.Hour))
	apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, at(2*time.Hour))
	apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, at(30*time.Hour))
	apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, at(35*time.Hour))
	apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, at(40*time.Hour))

	clk := clock.NewFake(at(72 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{
		Results:     24 * time.Hour,
		Transitions: 24 * time.Hour,
		Bucket:      time.Hour,
	}), nil)

	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("Cycle: %v", err)
	}
	wantWatermark := at(23 * time.Hour)
	if !rep.Watermark.Equal(wantWatermark) {
		t.Fatalf("watermark after cycle = %s, want %s", rep.Watermark, wantWatermark)
	}
	retentionCut := at(48 * time.Hour) // now - 24h

	// (a) Every surviving result is still rollup input for the next cycle.
	results := rowTimes(t, db, `SELECT at FROM results ORDER BY at`)
	if len(results) == 0 {
		t.Fatal("retention deleted every result, want the unrolled window kept")
	}
	for _, ts := range results {
		if ts.Before(rep.Watermark) {
			t.Errorf("result at %s survived, want nothing before the watermark %s", ts, rep.Watermark)
		}
	}

	// (b) The oldest survivor predates the wall-clock cutoff: the clamp, not
	// the period alone, decided it. Without the clamp it would be base+48h.
	if !results[0].Equal(wantWatermark) {
		t.Errorf("oldest surviving result = %s, want the watermark %s", results[0], wantWatermark)
	}
	if !results[0].Before(retentionCut) {
		t.Errorf("oldest surviving result %s is not older than the retention cutoff %s; the clamp was not exercised",
			results[0], retentionCut)
	}

	// (c) Retention still bites: everything older than both cutoffs is gone.
	if got := len(results); got != 18 { // 23h..40h hourly
		t.Errorf("results after prune = %d, want 18", got)
	}
	if rep.Pruned.Results != 22 { // 1h..22h
		t.Errorf("pruned results = %d, want 22", rep.Pruned.Results)
	}

	// Transitions: base+1h is older than both cutoffs and goes, base+2h stays as
	// the anchor the history window from the watermark needs, and the newer rows
	// survive because they are rollup input. base+30h outliving now-24h is the
	// clamp again: an unclamped cutoff of base+48h would have left only the
	// base+40h anchor.
	trs := rowTimes(t, db, `SELECT at FROM transitions ORDER BY at`)
	wantTransitions := []time.Time{at(2 * time.Hour), at(30 * time.Hour), at(35 * time.Hour), at(40 * time.Hour)}
	if len(trs) != len(wantTransitions) {
		t.Fatalf("transitions after prune = %v, want %v", trs, wantTransitions)
	}
	for i, want := range wantTransitions {
		if !trs[i].Equal(want) {
			t.Errorf("transition %d = %s, want %s", i, trs[i], want)
		}
	}
	if rep.Pruned.Transitions != 1 {
		t.Errorf("pruned transitions = %d, want 1 (only the row before the anchor)", rep.Pruned.Transitions)
	}
}

// TestBucketWidthChangeRebuildsWarmTier: the provider is read on every cycle,
// and a width change cannot be extended on top of the old rows — the two tilings
// overlap. The cycle clears the warm tier and reseeds; the next cycle rebuilds
// it at the new width only (D-RUP).
func TestBucketWidthChangeRebuildsWarmTier(t *testing.T) {
	db := openStore(t)
	seedHistory(t, db)
	ctx := context.Background()

	p := Policy{Bucket: 30 * time.Minute}
	provider := func() Policy { return p }
	clk := clock.NewFake(at(6 * time.Hour))
	r := New(db, clk, provider, nil)

	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("seed Cycle: %v", err)
	}
	if rep, err := r.Cycle(ctx); err != nil {
		t.Fatalf("30m Cycle: %v", err)
	} else if rep.Rollups != 4 { // two 30m buckets per resource
		t.Fatalf("30m cycle wrote %d rollups, want 4: %+v", rep.Rollups, rep)
	}
	if got := len(rollupSnapshot(t, db)); got != 4 {
		t.Fatalf("warm rows at 30m = %d, want 4", got)
	}

	p.Bucket = time.Hour
	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("width-change Cycle: %v", err)
	}
	if rep.Rollups != 0 {
		t.Errorf("width-change cycle wrote %d rollups, want 0", rep.Rollups)
	}
	if n := countRows(t, db, "rollups"); n != 0 {
		t.Fatalf("rollups after width change = %d, want 0", n)
	}
	wantSeed := at(4 * time.Hour) // cutoff 6h minus 2*1h
	wm, ok, err := db.RollupWatermark(ctx)
	if err != nil {
		t.Fatalf("RollupWatermark: %v", err)
	}
	if !ok || !wm.Equal(wantSeed) {
		t.Fatalf("watermark after width change = (%s, %v), want (%s, true)", wm, ok, wantSeed)
	}
	if !rep.Watermark.Equal(wantSeed) {
		t.Errorf("report watermark after width change = %s, want %s", rep.Watermark, wantSeed)
	}
	if bucket, ok, err := db.RollupBucket(ctx); err != nil {
		t.Fatalf("RollupBucket: %v", err)
	} else if !ok || bucket != time.Hour {
		t.Fatalf("stored bucket after width change = (%s, %v), want (1h, true)", bucket, ok)
	}

	rep, err = r.Cycle(ctx)
	if err != nil {
		t.Fatalf("rebuild Cycle: %v", err)
	}
	if rep.Rollups != 4 {
		t.Errorf("rebuild cycle wrote %d 1h rollups, want 4", rep.Rollups)
	}
	snap := rollupSnapshot(t, db)
	if len(snap) != 4 { // two buckets per resource, two resources
		t.Fatalf("rollup rows after rebuild = %d, want 4: %+v", len(snap), snap)
	}
	for _, row := range snap {
		if row.BucketSeconds != 3600 {
			t.Errorf("bucket %s width = %d, want 3600 after width change",
				row.BucketStart, row.BucketSeconds)
		}
		if !row.BucketStart.Equal(at(4*time.Hour)) && !row.BucketStart.Equal(at(5*time.Hour)) {
			t.Errorf("bucket start %s outside the new 1h tiling", row.BucketStart)
		}
	}
}

func TestDenseBucketDoesNotBlockMaintenance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	const width = 12 * time.Hour
	if err := db.SetRollupState(ctx, base, width); err != nil {
		t.Fatal(err)
	}

	// Two bursts of one transition per second, separated by a long UP
	// interval across the midpoint. Seed the log in one transaction.
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Close()
	if _, err := seed.ExecContext(ctx, `
		WITH RECURSIVE ticks(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM ticks WHERE n < 20001)
		INSERT INTO transitions(resource_kind, resource_id, to_state, at, config_generation, cause)
		SELECT 'group', 'core', CASE n%2 WHEN 0 THEN 'UP' ELSE 'DOWN' END,
		       strftime('%Y-%m-%dT%H:%M:%SZ', ?, (n + CASE WHEN n > 10000 THEN 20000 ELSE 0 END) || ' seconds'),
		       1, 'check' FROM ticks`, store.FormatTime(base)); err != nil {
		t.Fatal(err)
	}
	r := New(db, clock.NewFake(at(2*width)), fixedPolicy(Policy{Bucket: width}), nil)
	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Watermark.Equal(at(width)) {
		t.Fatalf("watermark = %v, want %v", rep.Watermark, at(width))
	}
	rows, err := db.Rollups(ctx, model.KindGroup, "core", base, at(2*width), 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rollups = (%v, %v), want two 12h buckets", rows, err)
	}
	first, second := rows[0], rows[1]
	if first.UpSeconds != 30001 || first.DownSeconds != 13199 || first.Observations != 20002 ||
		first.MaxGapSeconds != 20001 || !first.FirstObservationAt.Equal(base) || !first.LastObservationAt.Equal(at(40001*time.Second)) {
		t.Errorf("incorrect burst totals or gap: %+v", first)
	}
	if second.UpSeconds != 0 || second.DownSeconds != 43200 || second.UnknownSeconds != 0 ||
		second.Observations != 0 || second.MaxGapSeconds != 43200 {
		t.Errorf("last DOWN did not carry across the bucket boundary: %+v", second)
	}
}

// fakeTransitionStore serves transitions from memory using the store's exact
// boundary semantics (strictly before for LastTransitionBefore, inclusive on
// both ends for TransitionsBetween) and counts read/write calls.
type fakeTransitionStore struct {
	Store
	resources   []model.ResourceRef
	transitions []model.Transition
	calls       int
	lastTo      time.Time
	writes      int
}

func (f *fakeTransitionStore) ResourceIDs(ctx context.Context) ([]model.ResourceRef, error) {
	if f.resources != nil {
		return f.resources, nil
	}
	return f.Store.ResourceIDs(ctx)
}

func (f *fakeTransitionStore) LastTransitionBefore(_ context.Context, kind model.ResourceKind, id string, at time.Time) (*model.Transition, error) {
	var best *model.Transition
	for i := range f.transitions {
		tr := &f.transitions[i]
		if tr.ResourceKind != kind || tr.ResourceID != id || !tr.At.Before(at) {
			continue
		}
		if best == nil || tr.At.After(best.At) || (tr.At.Equal(best.At) && tr.ID > best.ID) {
			best = tr
		}
	}
	if best == nil {
		return nil, nil
	}
	cp := *best
	return &cp, nil
}

func (f *fakeTransitionStore) TransitionsBetween(_ context.Context, kind model.ResourceKind, id string, from, to time.Time, limit int) ([]model.Transition, error) {
	f.calls++
	f.lastTo = to
	if limit < 1 {
		return []model.Transition{}, nil
	}
	var out []model.Transition
	for _, tr := range f.transitions {
		if tr.ResourceKind != kind || tr.ResourceID != id || tr.At.Before(from) || tr.At.After(to) {
			continue
		}
		out = append(out, tr)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeTransitionStore) WriteRollups(ctx context.Context, rows []store.Rollup) error {
	f.writes++
	return f.Store.WriteRollups(ctx, rows)
}

func TestTransitionWindowExcludesToBoundary(t *testing.T) {
	db := openStore(t)
	ctx := t.Context()
	const width = time.Hour
	from, to := base, at(width)
	if err := db.SetRollupState(ctx, from, width); err != nil {
		t.Fatal(err)
	}

	trs := make([]model.Transition, maxTransitionsPerWindow)
	for i := 0; i < maxTransitionsPerWindow-1; i++ {
		trs[i] = model.Transition{
			ID:           int64(i + 1),
			ResourceKind: model.KindGroup,
			ResourceID:   "core",
			ToState:      model.StateUp,
			At:           from,
			Cause:        model.CauseCheck,
		}
	}
	trs[maxTransitionsPerWindow-1] = model.Transition{
		ID:           maxTransitionsPerWindow,
		ResourceKind: model.KindGroup,
		ResourceID:   "core",
		ToState:      model.StateDown,
		At:           to,
		Cause:        model.CauseCheck,
	}

	st := &fakeTransitionStore{
		Store:       db,
		resources:   []model.ResourceRef{{Kind: model.KindGroup, ID: "core"}},
		transitions: trs,
	}
	r := New(st, clock.NewFake(to), fixedPolicy(Policy{Bucket: width}), nil)
	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("Cycle: %v", err)
	}
	if st.calls != 1 {
		t.Fatalf("TransitionsBetween calls = %d, want 1 (row at to must not trigger splitting)", st.calls)
	}
	if wantLast := to.Add(-time.Second); !st.lastTo.Equal(wantLast) {
		t.Fatalf("TransitionsBetween to = %s, want %s", st.lastTo, wantLast)
	}
	if rep.Rollups != 1 {
		t.Fatalf("rollups written = %d, want 1", rep.Rollups)
	}
	rows, err := db.Rollups(ctx, model.KindGroup, "core", from, to, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Rollups = (%v, %v), want 1 row", rows, err)
	}
	row := rows[0]
	if row.UpSeconds != 3600 || row.DownSeconds != 0 || row.UnknownSeconds != 0 ||
		row.Observations != maxTransitionsPerWindow-1 || row.MaxGapSeconds != 0 {
		t.Errorf("unexpected bucket at to boundary: %+v", row)
	}
}

func TestDenseTransitionSplitPreservesMidTransitions(t *testing.T) {
	db := openStore(t)
	ctx := t.Context()
	const width = 2 * time.Minute
	from, mid, to := base, at(time.Minute), at(width)
	if err := db.SetRollupState(ctx, from, width); err != nil {
		t.Fatal(err)
	}

	var (
		trs    []model.Transition
		nextID int64 = 1
	)
	add := func(state model.State, when time.Time) {
		trs = append(trs, model.Transition{
			ID:           nextID,
			ResourceKind: model.KindGroup,
			ResourceID:   "core",
			ToState:      state,
			At:           when,
			Cause:        model.CauseCheck,
		})
		nextID++
	}
	// 10000 transitions before mid ending UP.
	for i := 0; i < 10000; i++ {
		state := model.StateDown
		if i%2 == 1 {
			state = model.StateUp
		}
		add(state, at(10*time.Second))
	}
	// Three same-second transitions exactly at mid ending DOWN.
	add(model.StateDown, mid)
	add(model.StateUp, mid)
	add(model.StateDown, mid)
	// 9998 transitions after mid ending UP.
	for i := 0; i < 9998; i++ {
		state := model.StateDown
		if i%2 == 1 {
			state = model.StateUp
		}
		add(state, at(90*time.Second))
	}

	st := &fakeTransitionStore{
		Store:       db,
		resources:   []model.ResourceRef{{Kind: model.KindGroup, ID: "core"}},
		transitions: trs,
	}
	r := New(st, clock.NewFake(to), fixedPolicy(Policy{Bucket: width}), nil)
	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("Cycle: %v", err)
	}
	if st.calls != 3 {
		t.Errorf("TransitionsBetween calls = %d, want 3 (full + left + right)", st.calls)
	}
	rows, err := db.Rollups(ctx, model.KindGroup, "core", from, to, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Rollups = (%v, %v), want 1 row", rows, err)
	}
	row := rows[0]
	if row.UnknownSeconds != 10 || row.UpSeconds != 80 || row.DownSeconds != 30 ||
		row.Observations != 20001 || row.MaxGapSeconds != 50 ||
		!row.FirstObservationAt.Equal(at(10*time.Second)) ||
		!row.LastObservationAt.Equal(at(90*time.Second)) {
		t.Errorf("split dropped, duplicated, or reordered transitions at mid: %+v", row)
	}
}

func TestUnsplittableOneSecondBurstFailsCleanly(t *testing.T) {
	db := openStore(t)
	ctx := t.Context()
	const width = 4 * time.Second
	from, to := base, at(width)
	if err := db.SetRollupState(ctx, from, width); err != nil {
		t.Fatal(err)
	}

	trs := make([]model.Transition, maxTransitionsPerWindow)
	for i := range trs {
		trs[i] = model.Transition{
			ID:           int64(i + 1),
			ResourceKind: model.KindGroup,
			ResourceID:   "core",
			ToState:      model.StateUp,
			At:           from,
			Cause:        model.CauseCheck,
		}
	}

	st := &fakeTransitionStore{
		Store:       db,
		resources:   []model.ResourceRef{{Kind: model.KindGroup, ID: "core"}},
		transitions: trs,
	}
	r := New(st, clock.NewFake(to), fixedPolicy(Policy{Bucket: width}), nil)
	_, err := r.Cycle(ctx)
	if err == nil || !strings.Contains(err.Error(), "within one second") {
		t.Fatalf("Cycle error = %v, want error mentioning within one second", err)
	}
	if st.writes != 0 {
		t.Errorf("WriteRollups calls = %d, want 0", st.writes)
	}
	if n := countRows(t, db, "rollups"); n != 0 {
		t.Errorf("rollups rows = %d, want 0", n)
	}
	if wm, ok, err := db.RollupWatermark(ctx); err != nil || !ok || !wm.Equal(from) {
		t.Errorf("watermark = (%s, %v, %v), want unchanged (%s, true, nil)", wm, ok, err, from)
	}
}

func TestMonitorDenseTransitionsSplit(t *testing.T) {
	db := openStore(t)
	ctx := t.Context()
	const width = 2 * time.Minute
	from, to := base, at(width)
	if err := db.SetRollupState(ctx, from, width); err != nil {
		t.Fatal(err)
	}
	observe(t, db, "api", at(20*time.Second))
	observe(t, db, "api", at(100*time.Second))

	var (
		trs    []model.Transition
		nextID int64 = 1
	)
	add := func(state model.State, when time.Time) {
		trs = append(trs, model.Transition{
			ID:           nextID,
			ResourceKind: model.KindMonitor,
			ResourceID:   "api",
			ToState:      state,
			At:           when,
			Cause:        model.CauseCheck,
		})
		nextID++
	}
	for i := 0; i < 10000; i++ {
		state := model.StateDown
		if i%2 == 1 {
			state = model.StateUp
		}
		add(state, at(10*time.Second))
	}
	for i := 0; i < 10001; i++ {
		state := model.StateDown
		if i%2 == 1 {
			state = model.StateUp
		}
		add(state, at(90*time.Second))
	}

	st := &fakeTransitionStore{
		Store:       db,
		resources:   []model.ResourceRef{{Kind: model.KindMonitor, ID: "api"}},
		transitions: trs,
	}
	r := New(st, clock.NewFake(to), fixedPolicy(Policy{Bucket: width}), nil)
	if _, err := r.Cycle(ctx); err != nil {
		t.Fatalf("Cycle: %v", err)
	}
	if st.calls != 3 {
		t.Errorf("TransitionsBetween calls = %d, want 3 (full + left + right)", st.calls)
	}
	row := readBucket(t, db, "api", from, to)
	if row.UnknownSeconds != 10 || row.UpSeconds != 80 || row.DownSeconds != 30 ||
		row.Observations != 2 || row.MaxGapSeconds != 80 ||
		!row.FirstObservationAt.Equal(at(20*time.Second)) ||
		!row.LastObservationAt.Equal(at(100*time.Second)) {
		t.Errorf("unexpected monitor dense-split bucket: %+v", row)
	}
}

type oneSamplePerSecond struct {
	Store
	start time.Time
}

func (s oneSamplePerSecond) ObservationsBetween(_ context.Context, _ string, from, to time.Time, limit int) ([]time.Time, error) {
	if from.Before(s.start) {
		from = s.start
	}
	if to.Before(from) {
		return nil, nil
	}
	samples := make([]time.Time, min(limit, int(to.Sub(from)/time.Second)+1))
	for i := range samples {
		samples[i] = from.Add(time.Duration(i) * time.Second)
	}
	return samples, nil
}

func TestDenseObservationsPreserveUncoveredPrefix(t *testing.T) {
	const day = 24 * time.Hour
	const width = 10 * day
	from := base.Truncate(width)
	start := from.Add(6 * day)
	to := from.Add(width)
	db := openStore(t)
	apply(t, db, model.KindMonitor, "api", "", model.StateUp, start)
	if err := db.SetRollupState(t.Context(), from, width); err != nil {
		t.Fatal(err)
	}
	r := New(oneSamplePerSecond{db, start}, clock.NewFake(to), fixedPolicy(Policy{Bucket: width}), nil)
	if _, err := r.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	row := readBucket(t, db, "api", from, to)
	if row.UnknownSeconds != 6*86400 || row.UpSeconds != 4*86400 || row.Observations != 4*86400 ||
		row.MaxGapSeconds != 1 || !row.FirstObservationAt.Equal(start) || !row.LastObservationAt.Equal(to.Add(-time.Second)) {
		t.Fatalf("want six uncovered days then four days of 1s observations, got %+v", row)
	}
}

// TestDenseObservationsPreserveUncoveredBuckets: a wide window whose later
// buckets are dense enough to force splitting must still emit the earlier,
// unobserved buckets as UNKNOWN. Splitting must not change which buckets exist.
func TestDenseObservationsPreserveUncoveredBuckets(t *testing.T) {
	const day = 24 * time.Hour
	const width = 4 * day
	from := base.Truncate(width)
	start := from.Add(width)
	to := start.Add(width)
	db := openStore(t)
	apply(t, db, model.KindMonitor, "api", "", model.StateUp, start)
	if err := db.SetRollupState(t.Context(), from, width); err != nil {
		t.Fatal(err)
	}
	r := New(oneSamplePerSecond{db, start}, clock.NewFake(to), fixedPolicy(Policy{Bucket: width}), nil)
	if _, err := r.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Rollups(t.Context(), model.KindMonitor, "api", from, to, 10)
	if err != nil {
		t.Fatalf("Rollups(api): %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("Rollups(api %s..%s) = %d rows, want 2: %+v", from, to, len(rows), rows)
	}
	seconds := int64(width / time.Second)
	uncovered, dense := rows[0], rows[1]
	if !uncovered.BucketStart.Equal(from) || uncovered.UnknownSeconds != seconds ||
		uncovered.UpSeconds != 0 || uncovered.DownSeconds != 0 || uncovered.Observations != 0 ||
		uncovered.MaxGapSeconds != seconds {
		t.Errorf("uncovered bucket = %+v, want %d UNKNOWN seconds and no observations",
			uncovered, seconds)
	}
	if !dense.BucketStart.Equal(start) || dense.UpSeconds != seconds ||
		dense.UnknownSeconds != 0 || dense.DownSeconds != 0 || dense.Observations != seconds ||
		dense.MaxGapSeconds != 1 || !dense.FirstObservationAt.Equal(start) ||
		!dense.LastObservationAt.Equal(to.Add(-time.Second)) {
		t.Errorf("dense bucket = %+v, want %d UP seconds of 1s observations", dense, seconds)
	}
}

// TestCatchUpIsBounded: a long gap advances at most maxBucketsPerCycle buckets
// per cycle, so one tick cannot do an unbounded amount of work.
func TestCatchUpIsBounded(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()

	apply(t, db, model.KindGroup, "core", "", model.StateUp, at(time.Hour))
	if err := db.SetRollupState(ctx, base, time.Hour); err != nil {
		t.Fatalf("seed rollup state: %v", err)
	}

	clk := clock.NewFake(at(30 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{Bucket: time.Hour}), nil)

	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("Cycle: %v", err)
	}
	if rep.Rollups != maxBucketsPerCycle {
		t.Fatalf("bounded cycle wrote %d rows, want %d", rep.Rollups, maxBucketsPerCycle)
	}
	// With no late-commit window one bucket of lag is kept, so the watermark
	// sits at the start of the last rolled bucket rather than after it.
	want := base.Add((maxBucketsPerCycle - 1) * time.Hour)
	if !rep.Watermark.Equal(want) {
		t.Errorf("watermark = %s, want %s", rep.Watermark, want)
	}
}

// TestLateCommitLagDoesNotStallCatchUp: the lag can span more buckets than one
// cycle's catch-up cap. The roll window has to be wider than the lag or the
// frontier would never move — every cycle would rewrite the same span and store
// the same point back, freezing warm history at the seed.
func TestLateCommitLagDoesNotStallCatchUp(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()

	// The anchor predates the window, so every bucket in it is observed.
	apply(t, db, model.KindGroup, "core", "", model.StateUp, at(-time.Minute))
	if err := db.SetRollupState(ctx, base, time.Minute); err != nil {
		t.Fatalf("seed rollup state: %v", err)
	}

	clk := clock.NewFake(at(2 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{
		Bucket:           time.Minute,
		LateCommitWindow: time.Hour, // 60 buckets, well past the 24-bucket cap
	}), nil)

	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("Cycle: %v", err)
	}
	// 60 buckets of repair window plus the 23 new buckets a capped cycle may
	// roll: one bucket of the cap is always the lag already re-rolled.
	if want := 60 + maxBucketsPerCycle - 1; rep.Rollups != want {
		t.Errorf("cycle wrote %d rollups, want %d", rep.Rollups, want)
	}
	// The frontier advanced by span-lag buckets instead of staying at the seed.
	if want := base.Add(23 * time.Minute); !rep.Watermark.Equal(want) {
		t.Errorf("watermark = %s, want %s (advanced past the seed)", rep.Watermark, want)
	}
}

// TestEmptyDatabaseIsClean: nothing to roll and nothing to prune is a successful
// no-op apart from recording the warm-tier start.
func TestEmptyDatabaseIsClean(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()

	clk := clock.NewFake(at(6 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{Bucket: time.Hour}), nil)

	for i := 0; i < 2; i++ {
		rep, err := r.Cycle(ctx)
		if err != nil {
			t.Fatalf("Cycle %d on empty DB: %v", i+1, err)
		}
		if rep.Resources != 0 || rep.Rollups != 0 {
			t.Errorf("Cycle %d on empty DB = %+v, want no work", i+1, rep)
		}
		if rep.Pruned != (store.PruneReport{}) {
			t.Errorf("Cycle %d on empty DB pruned %+v, want none", i+1, rep.Pruned)
		}
	}
	if n := countRows(t, db, "rollups"); n != 0 {
		t.Errorf("empty DB has %d rollup rows, want 0", n)
	}
}

// TestNilPolicyIsDisabled: no provider means maintenance is off, and it must not
// even seed a watermark.
func TestNilPolicyIsDisabled(t *testing.T) {
	db := openStore(t)
	clk := clock.NewFake(at(6 * time.Hour))
	r := New(db, clk, nil, nil)

	rep, err := r.Cycle(context.Background())
	if err != nil {
		t.Fatalf("Cycle with nil policy: %v", err)
	}
	if rep != (Report{}) {
		t.Errorf("nil-policy report = %+v, want zero", rep)
	}
	if _, ok, err := db.RollupWatermark(context.Background()); err != nil {
		t.Fatalf("RollupWatermark: %v", err)
	} else if ok {
		t.Error("nil policy seeded a watermark, want none")
	}
}

type maintenanceClock struct {
	*clock.Fake
	wait func(time.Duration)
}

func (c maintenanceClock) After(d time.Duration) <-chan time.Time {
	timer := c.Fake.After(d)
	c.wait(d)
	return timer
}

func TestRunCatchesUpBeforeNextHourlyCleanup(t *testing.T) {
	db := openStore(t)
	apply(t, db, model.KindGroup, "core", "", model.StateUp, at(-time.Minute))
	if err := db.SetRollupState(t.Context(), base, time.Minute); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clk := maintenanceClock{Fake: clock.NewFake(at(time.Hour))}
	clk.wait = func(d time.Duration) {
		if d == time.Hour {
			cancel()
			return
		}
		if d <= 0 || d > time.Minute || !clk.Now().Before(at(2*time.Hour)) {
			t.Fatalf("maintenance failed to catch up at %v, next wait %v", clk.Now(), d)
		}
		clk.Advance(d)
	}
	r := New(db, clk, fixedPolicy(Policy{Bucket: time.Minute, CleanupInterval: time.Hour}), nil)
	r.Run(ctx)

	cutoff := clk.Now().Truncate(time.Minute)
	if wm, _, err := db.RollupWatermark(t.Context()); err != nil || !wm.Equal(cutoff.Add(-time.Minute)) {
		t.Errorf("watermark = (%v, %v), want one repair bucket behind %v", wm, err, cutoff)
	}
	if got, want := countRows(t, db, "rollups"), int(cutoff.Sub(base)/time.Minute); got != want {
		t.Errorf("rolled %d of %d closed buckets before sleeping for an hour", got, want)
	}
}

func TestRunCatchUpRespectsShorterCleanupInterval(t *testing.T) {
	db := openStore(t)
	apply(t, db, model.KindGroup, "core", "", model.StateUp, at(-time.Minute))
	if err := db.SetRollupState(t.Context(), base, time.Hour); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var waits []time.Duration
	clk := maintenanceClock{Fake: clock.NewFake(at(30 * time.Hour))}
	clk.wait = func(d time.Duration) {
		waits = append(waits, d)
		cancel()
	}
	r := New(db, clk, fixedPolicy(Policy{Bucket: time.Hour, CleanupInterval: 5 * time.Minute}), nil)
	r.Run(ctx)

	if len(waits) != 1 || waits[0] != 5*time.Minute {
		t.Fatalf("waits = %v, want [5m] when CleanupInterval < Bucket", waits)
	}
	wantWM := base.Add((maxBucketsPerCycle - 1) * time.Hour)
	if wm, ok, err := db.RollupWatermark(t.Context()); err != nil || !ok || !wm.Equal(wantWM) {
		t.Errorf("watermark = (%s, %v, %v), want (%s, true, nil)", wm, ok, err, wantWM)
	}
}

func TestRunFallsBackToCleanupIntervalOnFailure(t *testing.T) {
	db := openStore(t)
	apply(t, db, model.KindGroup, "core", "", model.StateUp, at(-time.Minute))
	if err := db.SetRollupState(t.Context(), base, time.Minute); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var waits []time.Duration
	clk := maintenanceClock{Fake: clock.NewFake(at(time.Hour))}
	clk.wait = func(d time.Duration) {
		waits = append(waits, d)
		cancel()
	}
	st := &failingStore{Store: db, fail: true}
	r := New(st, clk, fixedPolicy(Policy{Bucket: time.Minute, CleanupInterval: time.Hour}), nil)
	r.Run(ctx)

	if len(waits) != 1 || waits[0] != time.Hour {
		t.Fatalf("waits = %v, want [1h] fallback after failed cycle", waits)
	}
	if wm, ok, err := db.RollupWatermark(t.Context()); err != nil || !ok || !wm.Equal(base) {
		t.Errorf("watermark = (%s, %v, %v), want unchanged (%s, true, nil)", wm, ok, err, base)
	}
}

func TestUnalignedWatermarkRejected(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wm      time.Time
		now     time.Time
		wantErr string
	}{
		{
			name:    "shorter than bucket",
			wm:      at(30 * time.Minute),
			now:     at(time.Hour),
			wantErr: "shorter than bucket width",
		},
		{
			name:    "non-multiple of bucket",
			wm:      at(30 * time.Minute),
			now:     at(2 * time.Hour),
			wantErr: "not aligned to bucket width",
		},
		{
			name:    "far behind cutoff",
			wm:      at(30 * time.Minute),
			now:     at((maxBucketsPerCycle + 6) * time.Hour),
			wantErr: "not aligned to bucket width",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openStore(t)
			ctx := t.Context()
			apply(t, db, model.KindGroup, "core", "", model.StateUp, base)
			if err := db.SetRollupState(ctx, tc.wm, time.Hour); err != nil {
				t.Fatal(err)
			}

			r := New(db, clock.NewFake(tc.now), fixedPolicy(Policy{Bucket: time.Hour}), nil)
			_, err := r.Cycle(ctx)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Cycle error = %v, want substring %q", err, tc.wantErr)
			}
			if n := countRows(t, db, "rollups"); n != 0 {
				t.Errorf("rollups rows = %d, want 0", n)
			}
			if wm, ok, err := db.RollupWatermark(ctx); err != nil || !ok || !wm.Equal(tc.wm) {
				t.Errorf("watermark = (%s, %v, %v), want unchanged (%s, true, nil)", wm, ok, err, tc.wm)
			}
		})
	}
}

// TestRunStopsOnContextCancel: the loop waits on the clock but must wake for
// cancellation immediately.
func TestRunStopsOnContextCancel(t *testing.T) {
	db := openStore(t)
	clk := clock.NewFake(at(6 * time.Hour))
	r := New(db, clk, fixedPolicy(Policy{Bucket: time.Hour, CleanupInterval: time.Hour}),
		slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()

	// Let the immediate cycle finish, then cancel while Run waits for the timer.
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
	if n := countRows(t, db, "rollups"); n != 0 {
		t.Errorf("run wrote %d rollups on an empty DB, want 0", n)
	}
	if _, ok, err := db.RollupWatermark(context.Background()); err != nil {
		t.Fatalf("RollupWatermark: %v", err)
	} else if !ok {
		t.Error("Run did not execute its immediate cycle")
	}
}
