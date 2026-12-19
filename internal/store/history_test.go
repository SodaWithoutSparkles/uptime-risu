package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// historyBase is the fixed clock origin of the history tests. A fake clock is
// pinned there so the database is byte-for-byte reproducible; none of these
// reads may consult a clock of their own (D23).
var historyBase = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

// historyDB opens a fresh test database with a clock pinned at historyBase.
func historyDB(t *testing.T) *DB {
	t.Helper()
	return openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(historyBase))
}

// transitionIDs projects a transition slice to its IDs, for order assertions.
func transitionIDs(rows []model.Transition) []int64 {
	out := make([]int64, len(rows))
	for i, r := range rows {
		out[i] = r.ID
	}
	return out
}

// 1. Round trip: every time-windowed read returns exactly the rows of the
// resource it was asked about, in the order the contract states, and never
// another resource's rows (§8.1, §8.2).
func TestHistoryTransitionReadsRoundTrip(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()

	a0 := historyBase
	a1 := historyBase.Add(30 * time.Second)
	a2 := historyBase.Add(60 * time.Second)
	w0 := historyBase.Add(10 * time.Second)
	w1 := historyBase.Add(90 * time.Second)

	// api: three transitions, ids 1, 2, 3.  web: ids 4, 5 with earlier and
	// later `at` values, so ID order and time order can be told apart below.
	idA0 := apply(t, db, model.KindMonitor, "api", "", model.StateUp, a0, 1)
	idA1 := apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, a1, 2)
	idA2 := apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, a2, 3)
	idW0 := apply(t, db, model.KindMonitor, "web", "", model.StateUp, w0, 1)
	idW1 := apply(t, db, model.KindMonitor, "web", model.StateUp, model.StateDown, w1, 1)

	// LastTransitionBefore is strict and single-resource.
	prev, err := db.LastTransitionBefore(ctx, model.KindMonitor, "api", a1)
	if err != nil {
		t.Fatalf("LastTransitionBefore(api, a1): %v", err)
	}
	if prev == nil || prev.ID != idA0 {
		t.Fatalf("LastTransitionBefore(api, a1) = %+v, want transition %d", prev, idA0)
	}
	if prev.ToState != model.StateUp || prev.FromState != "" {
		t.Errorf("predecessor state = %q -> %q, want \"\" -> UP", prev.FromState, prev.ToState)
	}

	// Strictly before the first transition there is no predecessor.
	none, err := db.LastTransitionBefore(ctx, model.KindMonitor, "api", a0)
	if err != nil {
		t.Fatalf("LastTransitionBefore(api, a0): %v", err)
	}
	if none != nil {
		t.Errorf("LastTransitionBefore(api, a0) = %+v, want nil (strict)", none)
	}

	// The most recent one wins; web's rows are never a candidate.
	prev, err = db.LastTransitionBefore(ctx, model.KindMonitor, "api", historyBase.Add(time.Hour))
	if err != nil {
		t.Fatalf("LastTransitionBefore(api, +1h): %v", err)
	}
	if prev == nil || prev.ID != idA2 {
		t.Fatalf("LastTransitionBefore(api, +1h) = %+v, want transition %d", prev, idA2)
	}

	// TransitionsBetween is inclusive and id-ordered; the other resource and
	// the same id under the other kind are excluded.
	api, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", a0, a1, 10)
	if err != nil {
		t.Fatalf("TransitionsBetween(api): %v", err)
	}
	if got, want := transitionIDs(api), []int64{idA0, idA1}; !equalInt64(got, want) {
		t.Errorf("TransitionsBetween(api) ids = %v, want %v", got, want)
	}
	web, err := db.TransitionsBetween(ctx, model.KindMonitor, "web", a0, historyBase.Add(time.Hour), 10)
	if err != nil {
		t.Fatalf("TransitionsBetween(web): %v", err)
	}
	if got, want := transitionIDs(web), []int64{idW0, idW1}; !equalInt64(got, want) {
		t.Errorf("TransitionsBetween(web) ids = %v, want %v", got, want)
	}
	// A group named "api" is a different resource than a monitor named "api".
	groups, err := db.TransitionsBetween(ctx, model.KindGroup, "api", a0, historyBase.Add(time.Hour), 10)
	if err != nil {
		t.Fatalf("TransitionsBetween(group api): %v", err)
	}
	if len(groups) != 0 {
		t.Errorf("TransitionsBetween(group api) = %+v, want no rows", groups)
	}

	// An empty window is an empty slice, not an error.
	empty, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", a1.Add(time.Second), a1.Add(2*time.Second), 10)
	if err != nil {
		t.Fatalf("TransitionsBetween(empty window): %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("TransitionsBetween(empty window) = %d rows, want 0", len(empty))
	}
}

// 2. Boundary inclusivity in [from, to]; LastTransitionBefore is strict at both
// the window's open and its interior points.
func TestHistoryTransitionBoundaries(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()

	t0 := historyBase
	t1 := historyBase.Add(30 * time.Second)
	t2 := historyBase.Add(60 * time.Second)
	id0 := apply(t, db, model.KindMonitor, "api", "", model.StateUp, t0, 1)
	id1 := apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, t1, 2)
	id2 := apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, t2, 3)

	// from == to == t1 returns the transition exactly at t1.
	at, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", t1, t1, 10)
	if err != nil {
		t.Fatalf("TransitionsBetween(t1, t1): %v", err)
	}
	if got, want := transitionIDs(at), []int64{id1}; !equalInt64(got, want) {
		t.Errorf("TransitionsBetween(t1, t1) ids = %v, want %v", got, want)
	}

	// Both ends inclusive: [t0, t2] returns all three.
	all, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", t0, t2, 10)
	if err != nil {
		t.Fatalf("TransitionsBetween(t0, t2): %v", err)
	}
	if got, want := transitionIDs(all), []int64{id0, id1, id2}; !equalInt64(got, want) {
		t.Errorf("TransitionsBetween(t0, t2) ids = %v, want %v", got, want)
	}

	// The open end is exclusive for the predecessor: strictly before t0 is nil,
	// and strictly before t1 is the row at t0, never the one at t1.
	if p, err := db.LastTransitionBefore(ctx, model.KindMonitor, "api", t0); err != nil || p != nil {
		t.Errorf("LastTransitionBefore(t0) = %+v (%v), want nil", p, err)
	}
	p, err := db.LastTransitionBefore(ctx, model.KindMonitor, "api", t1)
	if err != nil {
		t.Fatalf("LastTransitionBefore(t1): %v", err)
	}
	if p == nil || p.ID != id0 {
		t.Fatalf("LastTransitionBefore(t1) = %+v, want %d", p, id0)
	}
}

// 3. TransitionsAfter is the SSE replay path: ordered by transitions.id, never
// by at, bounded, and nothing after the highest id (§6.6, §10.3).
func TestTransitionsAfterReplay(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()

	a0 := historyBase
	w0 := historyBase.Add(-10 * time.Second) // earlier at, higher id
	a1 := historyBase.Add(time.Minute)

	idA0 := apply(t, db, model.KindMonitor, "api", "", model.StateUp, a0, 1)
	idW0 := apply(t, db, model.KindMonitor, "web", "", model.StateUp, w0, 1)
	idA1 := apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, a1, 2)

	// From nothing: everything, in id order even though web's at is earlier
	// than api's.
	all, err := db.TransitionsAfter(ctx, 0, 100)
	if err != nil {
		t.Fatalf("TransitionsAfter(0): %v", err)
	}
	if got, want := transitionIDs(all), []int64{idA0, idW0, idA1}; !equalInt64(got, want) {
		t.Errorf("TransitionsAfter(0) ids = %v, want %v (id order, not at order)", got, want)
	}

	// Resuming from the first event returns exactly the later ones.
	after, err := db.TransitionsAfter(ctx, idA0, 100)
	if err != nil {
		t.Fatalf("TransitionsAfter(idA0): %v", err)
	}
	if got, want := transitionIDs(after), []int64{idW0, idA1}; !equalInt64(got, want) {
		t.Errorf("TransitionsAfter(%d) ids = %v, want %v", idA0, got, want)
	}

	// At the head of the log there is nothing to replay.
	tail, err := db.TransitionsAfter(ctx, idA1, 100)
	if err != nil {
		t.Fatalf("TransitionsAfter(idA1): %v", err)
	}
	if len(tail) != 0 {
		t.Errorf("TransitionsAfter(head) = %d rows, want 0", len(tail))
	}

	// The limit bounds the replay.
	limited, err := db.TransitionsAfter(ctx, 0, 2)
	if err != nil {
		t.Fatalf("TransitionsAfter(0, 2): %v", err)
	}
	if got, want := transitionIDs(limited), []int64{idA0, idW0}; !equalInt64(got, want) {
		t.Errorf("TransitionsAfter(0, 2) ids = %v, want %v", got, want)
	}
}

// 4. OldestTransitionID is empty-safe, reports the floor, and the AUTOINCREMENT
// guarantee survives retention emptying the table (D14, §10.3).
func TestOldestTransitionIDAUTOINCREMENT(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	ctx := context.Background()
	db := openClockDBAt(t, path, clock.NewFake(historyBase))

	// An empty table is (0, false), not an error and not an ID.
	if id, ok, err := db.OldestTransitionID(ctx); err != nil || ok || id != 0 {
		t.Fatalf("OldestTransitionID(empty) = (%d, %v, %v), want (0, false, nil)", id, ok, err)
	}

	first := apply(t, db, model.KindMonitor, "api", "", model.StateUp, historyBase, 1)
	second := apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, historyBase.Add(time.Second), 2)
	if id, ok, err := db.OldestTransitionID(ctx); err != nil || !ok || id != first {
		t.Fatalf("OldestTransitionID = (%d, %v, %v), want (%d, true, nil)", id, ok, err, first)
	}

	// Retention empties the transitions table (§8.2): the floor is gone, so
	// replay is unavailable and the caller must be told so.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM transitions`)
		return err
	}); err != nil {
		t.Fatalf("delete all transitions: %v", err)
	}
	if id, ok, err := db.OldestTransitionID(ctx); err != nil || ok || id != 0 {
		t.Fatalf("OldestTransitionID(after delete) = (%d, %v, %v), want (0, false, nil)", id, ok, err)
	}

	// AUTOINCREMENT must keep issuing IDs above every ID ever used; a bare
	// rowid would restart at 1 and reuse `first` (D14).
	third := apply(t, db, model.KindMonitor, "api", "", model.StateUp, historyBase.Add(time.Minute), 3)
	if third <= second {
		t.Errorf("event ID after retention = %d, want > %d (ID reused)", third, second)
	}
	if id, ok, err := db.OldestTransitionID(ctx); err != nil || !ok || id != third {
		t.Fatalf("OldestTransitionID(after reinsert) = (%d, %v, %v), want (%d, true, nil)", id, ok, err, third)
	}
}

// TestHighestIssuedTransitionIDAUTOINCREMENT pins the upper bound the SSE
// handler compares a cursor against (§10.3): SQLite's AUTOINCREMENT counter, not
// MAX(id). Retention can delete the newest rows and an empty log has no MAX at
// all, but the counter survives both — and it must, because a client cursor
// above it is how the handler recognises a restored older backup.
func TestHighestIssuedTransitionIDAUTOINCREMENT(t *testing.T) {
	ctx := context.Background()
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(historyBase))

	// A table never written has no sqlite_sequence row: 0 is the head, not an
	// error and not a missing value.
	if id, err := db.HighestIssuedTransitionID(ctx); err != nil || id != 0 {
		t.Fatalf("HighestIssuedTransitionID(empty) = (%d, %v), want (0, nil)", id, err)
	}

	apply(t, db, model.KindMonitor, "api", "", model.StateUp, historyBase, 1)
	apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, historyBase.Add(time.Second), 2)
	third := apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, historyBase.Add(2*time.Second), 3)
	if id, err := db.HighestIssuedTransitionID(ctx); err != nil || id != third {
		t.Fatalf("HighestIssuedTransitionID = (%d, %v), want (%d, nil)", id, err, third)
	}

	// Retention deletes every row: MAX(id) becomes NULL while the counter, like
	// the one OldestTransitionID relies on, keeps issuing above every id used.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM transitions`)
		return err
	}); err != nil {
		t.Fatalf("delete all transitions: %v", err)
	}
	if id, err := db.HighestIssuedTransitionID(ctx); err != nil || id != third {
		t.Fatalf("HighestIssuedTransitionID(after delete) = (%d, %v), want (%d, nil): the counter must survive retention", id, err, third)
	}
	fourth := apply(t, db, model.KindMonitor, "api", "", model.StateUp, historyBase.Add(time.Minute), 4)
	if fourth <= third {
		t.Errorf("id after retention = %d, want > %d", fourth, third)
	}
	if id, err := db.HighestIssuedTransitionID(ctx); err != nil || id != fourth {
		t.Fatalf("HighestIssuedTransitionID(after reinsert) = (%d, %v), want (%d, nil)", id, err, fourth)
	}
}

// 5. limit <= 0 reads nothing rather than everything, and two rows stored in
// the same second keep the order they were written (§8.4, §6.6).
func TestHistoryLimitAndSameSecondOrder(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()

	t0 := historyBase
	up := apply(t, db, model.KindMonitor, "api", "", model.StateUp, t0, 1)
	down := apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, t0, 2)

	// Same `at`, true order is id order.
	same, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", t0, t0, 10)
	if err != nil {
		t.Fatalf("TransitionsBetween(same second): %v", err)
	}
	if got, want := transitionIDs(same), []int64{up, down}; !equalInt64(got, want) {
		t.Errorf("same-second ids = %v, want %v", got, want)
	}

	// "Most recent" is decided by (at, id): both rows share the second, so the
	// later-written one wins.
	p, err := db.LastTransitionBefore(ctx, model.KindMonitor, "api", t0.Add(time.Second))
	if err != nil {
		t.Fatalf("LastTransitionBefore: %v", err)
	}
	if p == nil || p.ID != down {
		t.Fatalf("LastTransitionBefore(same second) = %+v, want %d", p, down)
	}

	// limit 1 returns the first-written row.
	one, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", t0, t0, 1)
	if err != nil {
		t.Fatalf("TransitionsBetween(limit 1): %v", err)
	}
	if got, want := transitionIDs(one), []int64{up}; !equalInt64(got, want) {
		t.Errorf("limit-1 ids = %v, want %v", got, want)
	}

	// A non-positive limit reads nothing: four APIs, four empty answers.
	if rows, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", t0, t0, 0); err != nil || len(rows) != 0 {
		t.Errorf("TransitionsBetween(limit 0) = %d rows (%v), want 0", len(rows), err)
	}
	if rows, err := db.TransitionsAfter(ctx, 0, 0); err != nil || len(rows) != 0 {
		t.Errorf("TransitionsAfter(limit 0) = %d rows (%v), want 0", len(rows), err)
	}
	if rows, err := db.ObservationsBetween(ctx, "api", t0, t0, -1); err != nil || len(rows) != 0 {
		t.Errorf("ObservationsBetween(limit -1) = %d rows (%v), want 0", len(rows), err)
	}
	if rows, err := db.ResultsBetween(ctx, "api", t0, t0, 0); err != nil || len(rows) != 0 {
		t.Errorf("ResultsBetween(limit 0) = %d rows (%v), want 0", len(rows), err)
	}
}

// TestHistoryReadsAllocateForRowsNotForLimit covers the allocation property of
// every bounded history read: the fetch limit is a ceiling on the rows, not a
// guess at how many there are. Allocating to the limit made an empty one-second
// window cost megabytes (limit 300,000 for observations), which is a DoS
// surface on the anonymous history route (§4.4, §8.4).
//
// The capacity is asserted rather than the allocation, because cap is what the
// preallocation decided: an empty result must carry a page-sized slice, never
// limit slots.
func TestHistoryReadsAllocateForRowsNotForLimit(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()

	// One second, and the database holds no transitions or results at all.
	from := historyBase
	to := historyBase.Add(time.Second)

	// historyPageHint is the package's small initial page; 64 leaves room for a
	// doubled page without ever admitting a capacity derived from the limit.
	const wantMaxCap = 64
	checkCap := func(name string, length, capacity int) {
		t.Helper()
		if length != 0 {
			t.Errorf("%s returned %d rows from an empty database, want 0", name, length)
		}
		if capacity > wantMaxCap {
			t.Errorf("%s cap = %d, want <= %d: capacity must not be derived from the fetch limit",
				name, capacity, wantMaxCap)
		}
	}

	transitions, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", from, to, 20000)
	if err != nil {
		t.Fatalf("TransitionsBetween: %v", err)
	}
	checkCap("TransitionsBetween", len(transitions), cap(transitions))

	after, err := db.TransitionsAfter(ctx, 0, 20000)
	if err != nil {
		t.Fatalf("TransitionsAfter: %v", err)
	}
	checkCap("TransitionsAfter", len(after), cap(after))

	observations, err := db.ObservationsBetween(ctx, "api", from, to, 300000)
	if err != nil {
		t.Fatalf("ObservationsBetween: %v", err)
	}
	checkCap("ObservationsBetween", len(observations), cap(observations))

	results, err := db.ResultsBetween(ctx, "api", from, to, 300000)
	if err != nil {
		t.Fatalf("ResultsBetween: %v", err)
	}
	checkCap("ResultsBetween", len(results), cap(results))
}

// 6. ObservationsBetween returns the monitor's result timestamps, ascending and
// bounded; ResultsBetween returns the same rows newest first with nullable
// columns decoded (error/metadata present and absent) (§8.3.1, §12.1).
func TestResultsAndObservationsBetween(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()

	t0 := historyBase
	t1 := historyBase.Add(5 * time.Second)
	t2 := historyBase.Add(10 * time.Second)

	for _, r := range []CheckResult{
		{MonitorID: "api", At: t0, LatencyMS: 10, Class: model.ResultOK, OK: true},
		{MonitorID: "api", At: t1, LatencyMS: 3001, Class: model.ResultTimeout, Err: "boom", Metadata: `{"status":500}`},
		{MonitorID: "api", At: t2, LatencyMS: 11, Class: model.ResultOK, OK: true, Metadata: `{"status":200}`},
		{MonitorID: "web", At: t1, LatencyMS: 12, Class: model.ResultOK, OK: true},
	} {
		if err := db.RecordCheck(ctx, r); err != nil {
			t.Fatalf("RecordCheck(%s @ %s): %v", r.MonitorID, r.At, err)
		}
	}

	obs, err := db.ObservationsBetween(ctx, "api", t0, t2, 10)
	if err != nil {
		t.Fatalf("ObservationsBetween: %v", err)
	}
	wantObs := []time.Time{t0, t1, t2}
	if len(obs) != len(wantObs) {
		t.Fatalf("ObservationsBetween = %d rows, want %d (web excluded)", len(obs), len(wantObs))
	}
	for i := range wantObs {
		if !obs[i].Equal(wantObs[i]) {
			t.Errorf("observation %d = %s, want %s", i, obs[i], wantObs[i])
		}
	}

	// Bounded: the newest observation only.
	obsLimited, err := db.ObservationsBetween(ctx, "api", t0, t2, 1)
	if err != nil {
		t.Fatalf("ObservationsBetween(limit 1): %v", err)
	}
	if len(obsLimited) != 1 || !obsLimited[0].Equal(t0) {
		t.Errorf("ObservationsBetween(limit 1) = %v, want [%s]", obsLimited, t0)
	}

	// Newest first, with bounds inclusive on both ends.
	res, err := db.ResultsBetween(ctx, "api", t0, t1, 10)
	if err != nil {
		t.Fatalf("ResultsBetween: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("ResultsBetween = %d rows, want 2 (web excluded)", len(res))
	}
	if !res[0].At.Equal(t1) || !res[1].At.Equal(t0) {
		t.Errorf("ResultsBetween order = [%s, %s], want newest first", res[0].At, res[1].At)
	}
	if res[0].Class != model.ResultTimeout || res[0].OK || res[0].LatencyMS != 3001 {
		t.Errorf("result[0] = %+v, want timeout/!ok/3001", res[0])
	}
	if res[0].Err != "boom" || res[0].Metadata != `{"status":500}` {
		t.Errorf("result[0] nullable columns = (%q, %q), want (boom, {\"status\":500})", res[0].Err, res[0].Metadata)
	}
	// Absent diagnostics scan as empty, not as an error.
	if res[1].Err != "" || res[1].Metadata != "" {
		t.Errorf("result[1] nullable columns = (%q, %q), want empty", res[1].Err, res[1].Metadata)
	}

	// limit 1 is the newest row.
	resLimited, err := db.ResultsBetween(ctx, "api", t0, t2, 1)
	if err != nil {
		t.Fatalf("ResultsBetween(limit 1): %v", err)
	}
	if len(resLimited) != 1 || !resLimited[0].At.Equal(t2) {
		t.Errorf("ResultsBetween(limit 1) = %+v, want the %s row", resLimited, t2)
	}
}

// 7. Resource selectors are required: an empty kind, id or monitor id is a
// programming error, never a silent wildcard.
func TestHistoryReadsRequireResource(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()
	at := historyBase

	if _, err := db.LastTransitionBefore(ctx, "", "api", at); err == nil {
		t.Error("LastTransitionBefore accepted an empty kind")
	}
	if _, err := db.LastTransitionBefore(ctx, model.KindMonitor, "", at); err == nil {
		t.Error("LastTransitionBefore accepted an empty id")
	}
	if _, err := db.TransitionsBetween(ctx, model.KindMonitor, "", at, at, 10); err == nil {
		t.Error("TransitionsBetween accepted an empty id")
	}
	if _, err := db.ObservationsBetween(ctx, "", at, at, 10); err == nil {
		t.Error("ObservationsBetween accepted an empty monitor id")
	}
	if _, err := db.ResultsBetween(ctx, "", at, at, 10); err == nil {
		t.Error("ResultsBetween accepted an empty monitor id")
	}
}

// 8. Every read runs on the read pool, not the writer's connection. The writer
// is held inside an open transaction; the reads must still answer from the last
// committed snapshot, without blocking and without seeing the uncommitted row
// (§8.1, §8.4).
func TestHistoryReadsUseReadPool(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()

	committed := apply(t, db, model.KindMonitor, "api", "", model.StateUp, historyBase, 1)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	// Registered after historyDB's Close cleanup, so it runs first and cannot
	// leave the writer blocked.
	t.Cleanup(unblock)

	blocked := make(chan error, 1)
	go func() {
		blocked <- db.write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO transitions
					(resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				string(model.KindMonitor), "api", nil, string(model.StateDown),
				FormatTime(historyBase.Add(time.Minute)), 2, string(model.CauseCheck))
			if err != nil {
				return err
			}
			close(started)
			<-release
			return nil
		})
	}()
	<-started // the writer now holds an uncommitted transaction

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	rows, err := db.TransitionsAfter(readCtx, 0, 100)
	if err != nil {
		t.Fatalf("TransitionsAfter while the writer is busy: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != committed {
		t.Fatalf("read saw %d rows (%v), want only the committed transition %d",
			len(rows), transitionIDs(rows), committed)
	}
	if _, ok, err := db.OldestTransitionID(readCtx); err != nil || !ok {
		t.Errorf("OldestTransitionID while writing = (%v, %v), want a floor", ok, err)
	}
	if _, err := db.TransitionsBetween(readCtx, model.KindMonitor, "api", historyBase, historyBase.Add(time.Hour), 10); err != nil {
		t.Errorf("TransitionsBetween while writing: %v", err)
	}
	if _, err := db.LastTransitionBefore(readCtx, model.KindMonitor, "api", historyBase.Add(time.Hour)); err != nil {
		t.Errorf("LastTransitionBefore while writing: %v", err)
	}

	unblock()
	if err := <-blocked; err != nil {
		t.Fatalf("blocking write: %v", err)
	}
}

// 9. The reads race cleanly with the writer under -race: none of them touches
// the writer's state, and all of them return valid data while transitions and
// results are being written.
func TestHistoryReadsRaceWithWriter(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()

	apply(t, db, model.KindMonitor, "api", "", model.StateUp, historyBase, 1)

	const writers = 64
	writeErr := make(chan error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			at := historyBase.Add(time.Duration(i+1) * time.Second)
			if _, err := db.ApplyTransition(ctx, model.Transition{
				ResourceKind:     model.KindMonitor,
				ResourceID:       "api",
				FromState:        model.StateUp,
				ToState:          model.StateDown,
				At:               at,
				ConfigGeneration: int64(i + 2),
				Cause:            model.CauseCheck,
			}); err != nil {
				writeErr <- err
				return
			}
			if err := db.RecordCheck(ctx, CheckResult{
				MonitorID: "api",
				At:        at,
				LatencyMS: int64(i),
				Class:     model.ResultOK,
				OK:        true,
			}); err != nil {
				writeErr <- err
			}
		}(i)
	}

	readErr := make(chan error, 1)
	go func() {
		from := historyBase
		to := historyBase.Add(time.Hour)
		for j := 0; j < 300; j++ {
			if _, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", from, to, 1000); err != nil {
				readErr <- err
				return
			}
			if _, err := db.LastTransitionBefore(ctx, model.KindMonitor, "api", to); err != nil {
				readErr <- err
				return
			}
			if _, err := db.TransitionsAfter(ctx, 0, 1000); err != nil {
				readErr <- err
				return
			}
			if _, _, err := db.OldestTransitionID(ctx); err != nil {
				readErr <- err
				return
			}
			if _, err := db.ObservationsBetween(ctx, "api", from, to, 1000); err != nil {
				readErr <- err
				return
			}
			if _, err := db.ResultsBetween(ctx, "api", from, to, 1000); err != nil {
				readErr <- err
				return
			}
		}
		readErr <- nil
	}()

	wg.Wait()
	close(writeErr)
	for err := range writeErr {
		t.Fatalf("concurrent write: %v", err)
	}
	if err := <-readErr; err != nil {
		t.Fatalf("concurrent read: %v", err)
	}
}

func equalInt64(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
