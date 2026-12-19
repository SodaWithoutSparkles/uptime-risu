package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestPendingGroupRoundTrip covers the D11.3 repair markers: a group is recorded
// with the cause its failed pass carried, a second failure keeps the original
// created_at, the row is durable across a restart, and success deletes it.
func TestPendingGroupRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC))
	db := openClockDBAt(t, path, clk)
	ctx := context.Background()

	if got, err := db.PendingGroups(ctx); err != nil || len(got) != 0 {
		t.Fatalf("fresh PendingGroups = (%v, %v), want (empty, nil)", got, err)
	}

	createdAt := clk.Now()
	if err := db.SetPendingGroup(ctx, "edge", model.CauseDeadline); err != nil {
		t.Fatalf("SetPendingGroup: %v", err)
	}
	if err := db.SetPendingGroup(ctx, "other", model.CauseStaleness); err != nil {
		t.Fatalf("SetPendingGroup (other): %v", err)
	}
	got, err := db.PendingGroups(ctx)
	if err != nil {
		t.Fatalf("PendingGroups: %v", err)
	}
	want := map[string]model.Cause{"edge": model.CauseDeadline, "other": model.CauseStaleness}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PendingGroups = %v, want %v", got, want)
	}

	// A second failure of the same group refreshes the cause but not the
	// first-failure timestamp: the row is a repair marker, not a failure log.
	clk.Advance(time.Minute)
	if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
		t.Fatalf("SetPendingGroup (second failure): %v", err)
	}
	if got, err := db.PendingGroups(ctx); err != nil || got["edge"] != model.CauseCheck {
		t.Fatalf("PendingGroups after a second failure = (%v, %v), want edge cause check", got, err)
	}
	var createdAtRow string
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT created_at FROM pending_group_evaluations WHERE group_id = ?`, "edge").Scan(&createdAtRow); err != nil {
		t.Fatalf("read created_at: %v", err)
	}
	if want := FormatTime(createdAt); createdAtRow != want {
		t.Errorf("created_at = %q, want the first failure %q", createdAtRow, want)
	}

	// Durability is the point of the table: a restart must still see it.
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened := openClockDBAt(t, path, clk)
	got, err = reopened.PendingGroups(ctx)
	if err != nil {
		t.Fatalf("PendingGroups after reopen: %v", err)
	}
	if !reflect.DeepEqual(got, map[string]model.Cause{"edge": model.CauseCheck, "other": model.CauseStaleness}) {
		t.Fatalf("PendingGroups after reopen = %v, want both repairs", got)
	}

	// A committed (or no-change) evaluation clears its group, and deleting an
	// absent id is not an error.
	if err := reopened.DeletePendingGroup(ctx, "edge"); err != nil {
		t.Fatalf("DeletePendingGroup: %v", err)
	}
	if err := reopened.DeletePendingGroup(ctx, "edge"); err != nil {
		t.Fatalf("DeletePendingGroup (already gone): %v", err)
	}
	got, err = reopened.PendingGroups(ctx)
	if err != nil {
		t.Fatalf("PendingGroups after delete: %v", err)
	}
	if !reflect.DeepEqual(got, map[string]model.Cause{"other": model.CauseStaleness}) {
		t.Errorf("PendingGroups after delete = %v, want only other", got)
	}
}

// TestPendingGroupRejectsInvalidRows keeps a programming error out of the
// durable repair list: an empty id or cause cannot be retried meaningfully.
func TestPendingGroupRejectsInvalidRows(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	if err := db.SetPendingGroup(ctx, "", model.CauseCheck); err == nil {
		t.Error("SetPendingGroup with an empty group id = nil error, want failure")
	}
	if err := db.SetPendingGroup(ctx, "edge", ""); err == nil {
		t.Error("SetPendingGroup with an empty cause = nil error, want failure")
	}
	if err := db.DeletePendingGroup(ctx, ""); err == nil {
		t.Error("DeletePendingGroup with an empty group id = nil error, want failure")
	}
	if n := countRows(t, db, "pending_group_evaluations"); n != 0 {
		t.Errorf("pending rows after rejected writes = %d, want 0", n)
	}
}

// TestPendingGroupTableShape pins the migration's contract, which the engine's
// retry path relies on.
func TestPendingGroupTableShape(t *testing.T) {
	db := openTempDB(t)

	got := columns(t, db, "pending_group_evaluations")
	want := []string{"group_id", "cause", "created_at"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pending_group_evaluations columns = %v, want %v", got, want)
	}
}
