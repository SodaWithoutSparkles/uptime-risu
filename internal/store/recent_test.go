package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestRecentResultsNewestFirst covers the read the engine's boot path depends
// on: a monitor's results come back newest first, bounded by the caller's
// limit, and never mixed with another monitor's rows.
func TestRecentResultsNewestFirst(t *testing.T) {
	base := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))

	record := func(monitor string, offset time.Duration, ok bool, class model.ResultClass) {
		t.Helper()
		err := db.RecordCheck(context.Background(), CheckResult{
			MonitorID: monitor,
			At:        base.Add(offset),
			LatencyMS: 12,
			Class:     class,
			OK:        ok,
			Err:       "",
		})
		if err != nil {
			t.Fatalf("RecordCheck(%s, +%s): %v", monitor, offset, err)
		}
	}

	record("web", 0, true, model.ResultOK)
	record("web", time.Second, false, model.ResultAssertionFailed)
	record("web", 2*time.Second, true, model.ResultOK)
	record("other", 3*time.Second, true, model.ResultOK)

	got, err := db.RecentResults(context.Background(), "web", 10)
	if err != nil {
		t.Fatalf("RecentResults: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d results, want 3 (another monitor's rows are not ours)", len(got))
	}
	for i, want := range []time.Duration{2 * time.Second, time.Second, 0} {
		if !got[i].At.Equal(base.Add(want)) {
			t.Errorf("result %d at = %s, want %s", i, got[i].At, base.Add(want))
		}
	}
	if !got[0].OK || got[1].OK || !got[2].OK {
		t.Errorf("ok flags = %v, want [true false true]", []bool{got[0].OK, got[1].OK, got[2].OK})
	}
	if got[1].Class != model.ResultAssertionFailed {
		t.Errorf("class = %q, want %q", got[1].Class, model.ResultAssertionFailed)
	}

	// The limit is what bounds the boot walk (§5.4.2 thresholds are at most 10).
	limited, err := db.RecentResults(context.Background(), "web", 2)
	if err != nil {
		t.Fatalf("RecentResults with limit 2: %v", err)
	}
	if len(limited) != 2 || !limited[0].At.Equal(base.Add(2*time.Second)) {
		t.Errorf("limited = %d rows starting at %s, want 2 starting at %s",
			len(limited), limited[0].At, base.Add(2*time.Second))
	}

	// No results is a normal answer, not an error: a monitor may never have
	// been checked, or retention may have pruned its rows (§8.2).
	empty, err := db.RecentResults(context.Background(), "never-checked", 5)
	if err != nil {
		t.Fatalf("RecentResults for a monitor with no results: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("got %d rows for an unknown monitor, want 0", len(empty))
	}

	// A non-positive limit reads nothing rather than everything.
	none, err := db.RecentResults(context.Background(), "web", 0)
	if err != nil {
		t.Fatalf("RecentResults with limit 0: %v", err)
	}
	if len(none) != 0 {
		t.Errorf("got %d rows for limit 0, want 0", len(none))
	}
}

// TestRecentResultsSince covers the D10.6 lower bound: results observed at or
// after the open interval's start are returned (newest first), older ones are
// not, and the boundary observation itself is included. A zero since is exactly
// RecentResults.
func TestRecentResultsSince(t *testing.T) {
	base := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))
	ctx := context.Background()

	for _, offset := range []time.Duration{0, 10 * time.Second, 20 * time.Second, 30 * time.Second} {
		if err := db.RecordCheck(ctx, CheckResult{
			MonitorID: "web",
			At:        base.Add(offset),
			Class:     model.ResultOK,
			OK:        true,
		}); err != nil {
			t.Fatalf("RecordCheck(+%s): %v", offset, err)
		}
	}
	if err := db.RecordCheck(ctx, CheckResult{
		MonitorID: "other",
		At:        base.Add(20 * time.Second),
		Class:     model.ResultOK,
		OK:        true,
	}); err != nil {
		t.Fatalf("RecordCheck(other): %v", err)
	}

	since := base.Add(10 * time.Second)
	got, err := db.RecentResultsSince(ctx, "web", since, 10)
	if err != nil {
		t.Fatalf("RecentResultsSince: %v", err)
	}
	want := []time.Duration{30 * time.Second, 20 * time.Second, 10 * time.Second}
	if len(got) != len(want) {
		t.Fatalf("got %d results, want %d (at or after %s): %+v", len(got), len(want), since, got)
	}
	for i, offset := range want {
		if !got[i].At.Equal(base.Add(offset)) {
			t.Errorf("result %d at = %s, want %s", i, got[i].At, base.Add(offset))
		}
	}

	// The limit still applies after the bound.
	limited, err := db.RecentResultsSince(ctx, "web", since, 2)
	if err != nil {
		t.Fatalf("RecentResultsSince with limit 2: %v", err)
	}
	if len(limited) != 2 || !limited[0].At.Equal(base.Add(30*time.Second)) {
		t.Errorf("limited = %d rows starting at %s, want 2 starting at %s",
			len(limited), limited[0].At, base.Add(30*time.Second))
	}

	// A bound past every result is an empty answer, not an error.
	after, err := db.RecentResultsSince(ctx, "web", base.Add(time.Hour), 10)
	if err != nil {
		t.Fatalf("RecentResultsSince past the newest: %v", err)
	}
	if len(after) != 0 {
		t.Errorf("got %d results after the newest, want 0", len(after))
	}

	// A zero since is RecentResults: no lower bound at all.
	all, err := db.RecentResultsSince(ctx, "web", time.Time{}, 10)
	if err != nil {
		t.Fatalf("RecentResultsSince with zero since: %v", err)
	}
	plain, err := db.RecentResults(ctx, "web", 10)
	if err != nil {
		t.Fatalf("RecentResults: %v", err)
	}
	if len(all) != len(plain) || len(all) != 4 {
		t.Fatalf("zero-since = %d rows and RecentResults = %d, want both 4", len(all), len(plain))
	}
	for i := range all {
		if !all[i].At.Equal(plain[i].At) {
			t.Errorf("row %d at = %s, RecentResults has %s", i, all[i].At, plain[i].At)
		}
	}
}

// TestRecentResultsForGeneration covers D12.2: boot re-derives the hysteresis
// counters from the results recorded under the generation in force, so a row
// written by a check that was admitted under the previous generation is not
// evidence for the current one — even when its id is above the boundary
// watermark and its truncated at equals the boundary second.
//
// The timestamp and id bounds stay as a compatibility bound on top of the
// generation filter, and legacy rows (config_generation 0) are simply another
// generation value, so they never match a current generation of 1 or more.
func TestRecentResultsForGeneration(t *testing.T) {
	base := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))
	ctx := context.Background()

	record := func(monitor string, generation int64, offset time.Duration, ok bool) {
		t.Helper()
		class := model.ResultAssertionFailed
		if ok {
			class = model.ResultOK
		}
		if err := db.RecordCheck(ctx, CheckResult{
			MonitorID:        monitor,
			At:               base.Add(offset),
			Class:            class,
			OK:               ok,
			ConfigGeneration: generation,
		}); err != nil {
			t.Fatalf("RecordCheck(%s, gen %d): %v", monitor, generation, err)
		}
	}

	record("web", 1, 0, false)
	watermark, err := db.MaxResultID(ctx)
	if err != nil {
		t.Fatalf("MaxResultID: %v", err)
	}
	record("web", 1, time.Second, false)
	// The reload's wall second: a gen-1 row and a gen-2 row at the same at.
	record("web", 2, time.Second, false)
	record("web", 0, time.Second, false)
	record("other", 2, time.Second, false)

	// The generation filter alone separates the same-second rows.
	gen2, err := db.RecentResultsForGeneration(ctx, "web", 2, base, watermark, 10)
	if err != nil {
		t.Fatalf("RecentResultsForGeneration(gen 2): %v", err)
	}
	if len(gen2) != 1 {
		t.Fatalf("gen-2 rows = %d, want 1: %+v", len(gen2), gen2)
	}
	if gen2[0].ConfigGeneration != 2 || gen2[0].OK {
		t.Errorf("gen-2 row = %+v, want the gen-2 failure", gen2[0])
	}

	// The gen-1 rows above the watermark are the old check's row and nothing
	// else; the one at or below it stays excluded by the compatibility bound.
	gen1, err := db.RecentResultsForGeneration(ctx, "web", 1, base, watermark, 10)
	if err != nil {
		t.Fatalf("RecentResultsForGeneration(gen 1): %v", err)
	}
	if len(gen1) != 1 {
		t.Fatalf("gen-1 rows above the watermark = %d, want 1: %+v", len(gen1), gen1)
	}
	if gen1[0].ConfigGeneration != 1 || !gen1[0].At.Equal(base.Add(time.Second)) {
		t.Errorf("gen-1 row = %+v, want the +1s failure", gen1[0])
	}

	// Without the compatibility bounds every row of that generation is read.
	allGen1, err := db.RecentResultsForGeneration(ctx, "web", 1, time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("RecentResultsForGeneration(gen 1, unbounded): %v", err)
	}
	if len(allGen1) != 2 {
		t.Errorf("unbounded gen-1 rows = %d, want 2", len(allGen1))
	}

	// Legacy rows are generation 0; they match only a generation-0 read.
	legacy, err := db.RecentResultsForGeneration(ctx, "web", 0, time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("RecentResultsForGeneration(gen 0): %v", err)
	}
	if len(legacy) != 1 {
		t.Errorf("legacy rows = %d, want 1", len(legacy))
	}

	// Another monitor's rows are never returned.
	other, err := db.RecentResultsForGeneration(ctx, "other", 2, time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("RecentResultsForGeneration(other): %v", err)
	}
	if len(other) != 1 || other[0].MonitorID != "other" {
		t.Errorf("gen-2 rows for other = %+v, want exactly its own row", other)
	}

	// A limit still bounds the answer, and a non-positive limit reads nothing.
	limited, err := db.RecentResultsForGeneration(ctx, "web", 1, time.Time{}, 0, 1)
	if err != nil {
		t.Fatalf("RecentResultsForGeneration(limit 1): %v", err)
	}
	if len(limited) != 1 || !limited[0].At.Equal(base.Add(time.Second)) {
		t.Errorf("limited = %+v, want the newest gen-1 row", limited)
	}
	none, err := db.RecentResultsForGeneration(ctx, "web", 1, time.Time{}, 0, 0)
	if err != nil {
		t.Fatalf("RecentResultsForGeneration(limit 0): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("limit 0 returned %d rows, want 0", len(none))
	}
}

// TestMaxResultID covers the D11.2 insertion watermark read: 0 on an empty
// store, the newest results.id after writes, stable across a restart, and
// strictly increasing with every later row.
func TestMaxResultID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	base := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, path, clock.NewFake(base))
	ctx := context.Background()

	if id, err := db.MaxResultID(ctx); err != nil || id != 0 {
		t.Fatalf("empty MaxResultID = (%d, %v), want (0, nil)", id, err)
	}

	var ids []int64
	for i := 0; i < 3; i++ {
		if err := db.RecordCheck(ctx, CheckResult{
			MonitorID: "web", At: base.Add(time.Duration(i) * time.Second),
			Class: model.ResultOK, OK: true,
		}); err != nil {
			t.Fatalf("RecordCheck: %v", err)
		}
		id, err := db.MaxResultID(ctx)
		if err != nil {
			t.Fatalf("MaxResultID: %v", err)
		}
		ids = append(ids, id)
	}
	if ids[0] >= ids[1] || ids[1] >= ids[2] {
		t.Errorf("MaxResultID sequence = %v, want strictly increasing", ids)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened := openClockDBAt(t, path, clock.NewFake(base))
	if id, err := reopened.MaxResultID(ctx); err != nil || id != ids[2] {
		t.Errorf("MaxResultID after reopen = (%d, %v), want (%d, nil)", id, err, ids[2])
	}
}

// TestRecentResultsSinceIDExcludesSameSecondRows covers the case the timestamp
// bound cannot: two results at the same second, the older one excluded by the
// generation watermark and the newer one counted.
func TestRecentResultsSinceIDExcludesSameSecondRows(t *testing.T) {
	base := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))
	ctx := context.Background()

	if err := db.RecordCheck(ctx, CheckResult{
		MonitorID: "web", At: base, Class: model.ResultAssertionFailed,
	}); err != nil {
		t.Fatalf("RecordCheck (pre-boundary): %v", err)
	}
	watermark, err := db.MaxResultID(ctx)
	if err != nil {
		t.Fatalf("MaxResultID: %v", err)
	}
	if err := db.RecordCheck(ctx, CheckResult{
		MonitorID: "web", At: base, Class: model.ResultOK, OK: true,
	}); err != nil {
		t.Fatalf("RecordCheck (post-boundary): %v", err)
	}

	// Both rows are at exactly the boundary second; only the id bound separates
	// them.
	bounded, err := db.RecentResultsSinceID(ctx, "web", base, watermark, 10)
	if err != nil {
		t.Fatalf("RecentResultsSinceID: %v", err)
	}
	if len(bounded) != 1 {
		t.Fatalf("bounded rows = %d, want 1: %+v", len(bounded), bounded)
	}
	if !bounded[0].OK {
		t.Errorf("bounded row class = %q, want the post-boundary success", bounded[0].Class)
	}

	// A zero watermark is the old method: the timestamp bound alone.
	all, err := db.RecentResultsSinceID(ctx, "web", base, 0, 10)
	if err != nil {
		t.Fatalf("RecentResultsSinceID with zero watermark: %v", err)
	}
	if len(all) != 2 {
		t.Errorf("unbounded rows = %d, want both same-second rows", len(all))
	}

	// A watermark past every row returns nothing, not an error.
	empty, err := db.RecentResultsSinceID(ctx, "web", base, watermark+1, 10)
	if err != nil {
		t.Fatalf("RecentResultsSinceID past the watermark: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("rows above the watermark = %d, want 0", len(empty))
	}
}
