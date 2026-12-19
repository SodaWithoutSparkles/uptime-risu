package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// This file pins the query plans of the two time-windowed transition reads
// (§8.2, §8.4, migration 7). transitions_resource_idx is
// (resource_kind, resource_id, id), so it can find a resource but not a time
// range: every window read of a long-lived resource walked that resource's whole
// transition log. transitions_window_idx adds (resource_kind, resource_id, at),
// which is the range both queries filter on.
//
// The statements come from history.go, so the plan is the plan the reads run:
// a duplicated copy could be satisfied by an index the real query never uses.

// explainQueryPlan runs EXPLAIN QUERY PLAN for one statement and returns the
// detail line of every plan row, in the order SQLite emitted them.
func explainQueryPlan(t *testing.T, db *DB, query string, args ...any) []string {
	t.Helper()

	rows, err := db.ReadDB().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()

	var plan []string
	for rows.Next() {
		var (
			id     int
			parent int
			unused int
			detail string
		)
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan EXPLAIN QUERY PLAN: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate EXPLAIN QUERY PLAN: %v", err)
	}
	return plan
}

// assertWindowIndexPlan checks the plan the migration exists for: the new index
// supplies the time range and no full scan of transitions remains. wantSort
// asserts whether SQLite sorts the matched rows itself; the window read must not
// (its ORDER BY is the index order, so the scan stops at LIMIT), while the Go
// sort by id happens after the rows are read.
func assertWindowIndexPlan(t *testing.T, name string, plan []string, wantSort bool) {
	t.Helper()

	if !strings.Contains(strings.Join(plan, "\n"), "transitions_window_idx") {
		t.Errorf("%s plan does not use transitions_window_idx: %v", name, plan)
	}
	sorted := false
	for _, detail := range plan {
		// "SCAN transitions" with no USING is a full table scan; the index forms
		// ("SCAN transitions USING ...") are not.
		if strings.HasPrefix(detail, "SCAN transitions") && !strings.Contains(detail, "USING") {
			t.Errorf("%s full-scans transitions: %s", name, detail)
		}
		if strings.Contains(detail, "USE TEMP B-TREE FOR ORDER BY") {
			sorted = true
		}
	}
	if sorted != wantSort {
		t.Errorf("%s plan sort = %v, want %v: %v", name, sorted, wantSort, plan)
	}
}

// TestTransitionsWindowIndexPlan covers migration 7: with a resource holding
// many transitions, an empty window still has to answer, and both window reads
// must plan through transitions_window_idx rather than the resource index.
//
// The ids are also checked here because a new index must not change what the
// reads mean. TransitionsBetween orders by id (the log's ordering authority);
// LastTransitionBefore orders by at then id, and the (kind, id, at) index
// carries the rowid — which IS transitions.id — as its last key, so a backward
// scan of the index yields at DESC, id DESC directly.
func TestTransitionsWindowIndexPlan(t *testing.T) {
	db := historyDB(t)
	ctx := context.Background()

	// The empty window sits before every row, so both reads are asked a
	// question the fixtures answer with nothing.
	emptyFrom := historyBase
	emptyTo := historyBase.Add(time.Hour)

	// Many transitions after the empty window: the resource's log is large
	// enough that a per-resource scan is what the old plan did.
	const many = 500
	for i := 0; i < many; i++ {
		apply(t, db, model.KindMonitor, "api", "", model.StateUp,
			historyBase.Add(2*time.Hour+time.Duration(i)*time.Minute), 1)
	}
	for i := 0; i < 50; i++ {
		apply(t, db, model.KindGroup, "core", "", model.StateUp,
			historyBase.Add(2*time.Hour+time.Duration(i)*time.Minute), 1)
	}

	// Two transitions in the same second: at has no order between them, id does.
	tieAt := historyBase.Add(30 * time.Hour)
	tie1 := apply(t, db, model.KindMonitor, "api", "", model.StateDown, tieAt, 1)
	tie2 := apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, tieAt, 1)

	// id order is not at order: a transition written later can carry an earlier
	// at (a check that started earlier and finished later). The at-ordered scan
	// reads the higher id first; the returned slice must still be id order.
	lateAt := historyBase.Add(40 * time.Hour)
	earlyAt := lateAt.Add(-time.Hour)
	late := apply(t, db, model.KindMonitor, "api", model.StateUp, model.StateDown, lateAt, 1)
	early := apply(t, db, model.KindMonitor, "api", model.StateDown, model.StateUp, earlyAt, 1)
	if early <= late {
		t.Fatalf("out-of-order fixture ids = (%d, %d), want the later write to have the higher id", early, late)
	}

	// An empty window on a resource with many transitions is no rows, not an
	// error and not a fallback scan.
	rows, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", emptyFrom, emptyTo, 20000)
	if err != nil {
		t.Fatalf("TransitionsBetween(empty window): %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("TransitionsBetween(empty window) = %d rows, want 0", len(rows))
	}

	// The predecessor before the resource's first row is absent, and its plan
	// is the same range read.
	before, err := db.LastTransitionBefore(ctx, model.KindMonitor, "api", emptyFrom)
	if err != nil {
		t.Fatalf("LastTransitionBefore(before all rows): %v", err)
	}
	if before != nil {
		t.Fatalf("LastTransitionBefore(before all rows) = %+v, want nil", before)
	}

	// Ordering is unchanged by the index: the id tie-break is what separates
	// same-second rows, in both directions.
	latest, err := db.LastTransitionBefore(ctx, model.KindMonitor, "api", tieAt.Add(time.Second))
	if err != nil {
		t.Fatalf("LastTransitionBefore(tie): %v", err)
	}
	if latest == nil || latest.ID != tie2 {
		t.Errorf("LastTransitionBefore(tie) = %+v, want the higher id %d of the tie", latest, tie2)
	}
	tied, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", tieAt, tieAt, 10)
	if err != nil {
		t.Fatalf("TransitionsBetween(tie): %v", err)
	}
	if got, want := transitionIDs(tied), []int64{tie1, tie2}; !equalInt64(got, want) {
		t.Errorf("TransitionsBetween(tie) ids = %v, want %v", got, want)
	}

	// The whole out-of-order window is complete (two rows, well below the cap),
	// so the answer is the full set in id order, not the at order the scan
	// produced.
	outOfOrder, err := db.TransitionsBetween(ctx, model.KindMonitor, "api", earlyAt, lateAt, 10)
	if err != nil {
		t.Fatalf("TransitionsBetween(out of order at): %v", err)
	}
	if got, want := transitionIDs(outOfOrder), []int64{late, early}; !equalInt64(got, want) {
		t.Errorf("TransitionsBetween(out of order at) ids = %v, want id order %v", got, want)
	}

	lastPlan := explainQueryPlan(t, db, lastTransitionBeforeQuery,
		string(model.KindMonitor), "api", FormatTime(emptyFrom))
	// Observed: [SEARCH transitions USING INDEX transitions_window_idx
	// (resource_kind=? AND resource_id=? AND at<?)] — no sort. at is the last
	// key column and id (the rowid) follows it implicitly, so a backward scan
	// delivers at DESC, id DESC for free.
	assertWindowIndexPlan(t, "LastTransitionBefore", lastPlan, false)

	// TransitionsBetween filters on the at range and returns id order. The SQL
	// orders by (at, id) — the index key order, with the rowid (id) as the
	// implicit tie-break — so the scan stops at the row cap and SQLite does not
	// sort the matched set. The id order the callers see is produced in Go after
	// the scan, which is exact whenever the set is complete (the API refuses a
	// window that returns the cap). Observed: [SEARCH transitions USING INDEX
	// transitions_window_idx (...)] with no USE TEMP B-TREE FOR ORDER BY.
	betweenPlan := explainQueryPlan(t, db, transitionsBetweenQuery,
		string(model.KindMonitor), "api", FormatTime(emptyFrom), FormatTime(emptyTo), 20000)
	assertWindowIndexPlan(t, "TransitionsBetween", betweenPlan, false)

	t.Logf("LastTransitionBefore plan: %v", lastPlan)
	t.Logf("TransitionsBetween plan: %v", betweenPlan)
}
