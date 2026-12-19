package phase7verify

import (
	"context"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/history"
	"github.com/sodawithoutsparkles/uptime-risu/internal/maintenance"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// TestVerifyRollupWidthChangeAndRepair covers D-RUP's rebuild-on-width-change
// rule and the one-bucket lag that repairs a late commit.
func TestVerifyRollupWidthChangeAndRepair(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(at(6 * time.Hour))
	db, err := store.OpenWithClock(t.TempDir()+"/risu.db", clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	applyTransition(t, db, model.KindMonitor, "m", "", model.StateUp, at(3*time.Hour))
	applyTransition(t, db, model.KindMonitor, "m", model.StateUp, model.StateDown, at(4*time.Hour+30*time.Minute))
	applyTransition(t, db, model.KindMonitor, "m", model.StateDown, model.StateUp, at(5*time.Hour+30*time.Minute))
	for _, d := range []time.Duration{4*time.Hour + 10*time.Minute, 4*time.Hour + 40*time.Minute,
		5*time.Hour + 10*time.Minute, 5*time.Hour + 40*time.Minute} {
		recordResult(t, db, "m", at(d), true)
	}

	policy := maintenance.Policy{Bucket: 30 * time.Minute}
	r := maintenance.New(db, clk, func() maintenance.Policy { return policy }, nil)

	if _, err := r.Cycle(ctx); err != nil { // seeds the watermark only
		t.Fatalf("seed cycle: %v", err)
	}
	if rep, err := r.Cycle(ctx); err != nil {
		t.Fatalf("30m cycle: %v", err)
	} else if rep.Rollups != 2 {
		t.Fatalf("30m cycle wrote %d rows, want 2", rep.Rollups)
	}
	if n := scalarInt(t, db, `SELECT count(*) FROM rollups WHERE bucket_seconds = 1800`); n != 2 {
		t.Fatalf("30m rows = %d, want 2", n)
	}

	// Width change: old rows must be gone and the watermark reseeded at
	// cutoff-2*bucket under the new width.
	policy.Bucket = time.Hour
	rep, err := r.Cycle(ctx)
	if err != nil {
		t.Fatalf("width-change cycle: %v", err)
	}
	if rep.Rollups != 0 {
		t.Errorf("width-change cycle wrote %d rows, want 0", rep.Rollups)
	}
	if n := scalarInt(t, db, `SELECT count(*) FROM rollups`); n != 0 {
		t.Fatalf("rollups after width change = %d, want 0", n)
	}
	wm, ok, err := db.RollupWatermark(ctx)
	if err != nil || !ok || !wm.Equal(at(4*time.Hour)) {
		t.Fatalf("watermark after width change = (%s, %v, %v), want 4h,true", wm, ok, err)
	}

	// Next cycle rebuilds only one-hour buckets on the new grid.
	if rep, err = r.Cycle(ctx); err != nil {
		t.Fatalf("rebuild cycle: %v", err)
	} else if rep.Rollups != 2 {
		t.Errorf("rebuild cycle wrote %d rows, want 2", rep.Rollups)
	}
	rows, err := db.Rollups(ctx, model.KindMonitor, "m", at(0), at(24*time.Hour), 100)
	if err != nil {
		t.Fatalf("read rollups: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows after rebuild = %d, want 2: %+v", len(rows), rows)
	}
	for _, row := range rows {
		if row.BucketSeconds != 3600 {
			t.Errorf("row %s width = %d, want 3600", row.BucketStart, row.BucketSeconds)
		}
	}

	// Late commit in the last rolled bucket: the next cycle must rewrite that
	// bucket in place, not duplicate it.
	before := rows[1]
	applyTransition(t, db, model.KindMonitor, "m", model.StateUp, model.StateDown, at(5*time.Hour+45*time.Minute))
	if rep, err = r.Cycle(ctx); err != nil {
		t.Fatalf("repair cycle: %v", err)
	} else if rep.Rollups != 1 {
		t.Errorf("repair cycle wrote %d rows, want 1", rep.Rollups)
	}
	if n := scalarInt(t, db, `SELECT count(*) FROM rollups`); n != 2 {
		t.Fatalf("rows after repair = %d, want 2 (no duplicate)", n)
	}
	afterRows, err := db.Rollups(ctx, model.KindMonitor, "m", at(0), at(24*time.Hour), 100)
	if err != nil {
		t.Fatalf("read repaired rollups: %v", err)
	}
	if len(afterRows) != 2 {
		t.Fatalf("repaired rows = %d, want 2", len(afterRows))
	}
	repaired := afterRows[1]
	if repaired.BucketStart != before.BucketStart {
		t.Errorf("repaired bucket start = %s, want %s", repaired.BucketStart, before.BucketStart)
	}
	if repaired.UpSeconds != 900 || repaired.DownSeconds != 2700 {
		t.Errorf("repaired last bucket = up %d down %d, want up 900 down 2700",
			repaired.UpSeconds, repaired.DownSeconds)
	}
}

// TestVerifyTransitionPruneAnchor covers §8.2/D-RET: the newest pre-cutoff
// transition per resource is the history anchor, survives, and makes a query
// from the cutoff reconstruct the opening state; a rerun deletes nothing.
func TestVerifyTransitionPruneAnchor(t *testing.T) {
	ctx := context.Background()
	db := openVerifyStore(t)
	cutoff := at(10 * time.Hour)

	// monitor a: anchor at 5h UP, then a row inside the retained window.
	applyTransition(t, db, model.KindMonitor, "a", "", model.StateUp, at(1*time.Hour))
	applyTransition(t, db, model.KindMonitor, "a", model.StateUp, model.StateDown, at(3*time.Hour))
	applyTransition(t, db, model.KindMonitor, "a", model.StateDown, model.StateUp, at(5*time.Hour))
	applyTransition(t, db, model.KindMonitor, "a", model.StateUp, model.StateDown, at(11*time.Hour))
	// monitor b: anchor at 2h UP.
	applyTransition(t, db, model.KindMonitor, "b", "", model.StateUp, at(2*time.Hour))
	applyTransition(t, db, model.KindMonitor, "b", model.StateUp, model.StateDown, at(12*time.Hour))

	if n := scalarInt(t, db, `SELECT count(*) FROM transitions`); n != 6 {
		t.Fatalf("seeded transitions = %d, want 6", n)
	}
	rep, err := db.Prune(ctx, store.PrunePolicy{TransitionsBefore: cutoff})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if rep.Transitions != 2 {
		t.Errorf("pruned transitions = %d, want 2 (4 pre-cutoff minus 2 anchors)", rep.Transitions)
	}
	if n := scalarInt(t, db, `SELECT count(*) FROM transitions`); n != 4 {
		t.Fatalf("transitions after prune = %d, want 4 (2 anchors + 2 in-window)", n)
	}

	for _, tc := range []struct {
		id       string
		wantFrom model.State
		wantAt   time.Time
	}{
		{"a", model.StateUp, at(5 * time.Hour)},
		{"b", model.StateUp, at(2 * time.Hour)},
	} {
		prev, err := db.LastTransitionBefore(ctx, model.KindMonitor, tc.id, cutoff)
		if err != nil {
			t.Fatalf("LastTransitionBefore(%s): %v", tc.id, err)
		}
		if prev == nil || prev.ToState != tc.wantFrom || !prev.At.Equal(tc.wantAt) {
			t.Fatalf("LastTransitionBefore(%s, cutoff) = %+v, want %s at %s", tc.id, prev, tc.wantFrom, tc.wantAt)
		}
		rows, err := db.TransitionsBetween(ctx, model.KindMonitor, tc.id, cutoff, cutoff.Add(4*time.Hour), 100)
		if err != nil {
			t.Fatalf("TransitionsBetween(%s): %v", tc.id, err)
		}
		summary := history.FromTransitions(prev, rows, nil, history.Window{From: cutoff, To: cutoff.Add(4 * time.Hour)})
		if len(summary.Intervals) == 0 {
			t.Fatalf("%s: no intervals reconstructed", tc.id)
		}
		if got := summary.Intervals[0]; got.State != tc.wantFrom || !got.From.Equal(cutoff) {
			t.Errorf("%s opening interval = %s from %s, want %s from %s",
				tc.id, got.State, got.From, tc.wantFrom, cutoff)
		}
	}

	// Rerun with the same policy converges and deletes nothing.
	rep, err = db.Prune(ctx, store.PrunePolicy{TransitionsBefore: cutoff})
	if err != nil {
		t.Fatalf("rerun Prune: %v", err)
	}
	if rep.Transitions != 0 {
		t.Errorf("rerun pruned %d transitions, want 0", rep.Transitions)
	}
	if n := scalarInt(t, db, `SELECT count(*) FROM transitions`); n != 4 {
		t.Errorf("transitions after rerun = %d, want 4", n)
	}
}
