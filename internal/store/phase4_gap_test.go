package store

// Independent Phase 4 store gap-filling verification (§8.4, §9.1, §9.3).
// Additive only. Exercises the real SQLite path: resolve+jobs atomicity, the
// open-incident backstop, and resolved filtering BEFORE LIMIT.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

var pvGapBase = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

// 1. ResolveIncident and its resolved-event jobs are ONE transaction: forcing
// the job INSERT to fail leaves the incident OPEN and writes no job.
func TestPVGapResolveAtomicOnJobFailure(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	id := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		OpenedAt:     pvGapBase,
		ResultClass:  model.ResultUnreachable,
	}, nil)

	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`CREATE TRIGGER pv_gap_force_job_failure BEFORE INSERT ON notification_jobs
			 BEGIN SELECT RAISE(ABORT, 'pv gap forced failure'); END`)
		return err
	}); err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}

	_, err := db.ResolveIncident(ctx, model.KindMonitor, "api", pvGapBase.Add(time.Hour),
		[]NotificationJob{{Destination: "hooks", Event: "resolved", State: JobQueued}})
	if err == nil {
		t.Fatal("ResolveIncident succeeded while the job INSERT was forced to fail")
	}
	if !strings.Contains(err.Error(), "pv gap forced failure") {
		t.Fatalf("ResolveIncident failed for the wrong reason: %v", err)
	}

	in, open, err := db.OpenIncidentFor(ctx, model.KindMonitor, "api")
	if err != nil {
		t.Fatalf("OpenIncidentFor: %v", err)
	}
	if !open || in.ID != id {
		t.Errorf("incident not open after a failed resolve: open=%v id=%d want %d", open, in.ID, id)
	}
	if !in.ResolvedAt.IsZero() {
		t.Errorf("resolved_at = %v, want zero (rollback must undo the UPDATE)", in.ResolvedAt)
	}
	if n := countRows(t, db, "notification_jobs"); n != 0 {
		t.Errorf("notification_jobs rows = %d, want 0", n)
	}
}

// 2. The open-incident uniqueness rule rejects a second open incident for the
// same (kind, id) with ErrIncidentOpen and writes neither the row nor its jobs.
func TestPVGapOpenIncidentDedupBackstop(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	first := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		OpenedAt:     pvGapBase,
	}, []NotificationJob{{Destination: "hooks", Event: "opened", State: JobQueued}})

	_, err := db.OpenIncident(ctx, Incident{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		OpenedAt:     pvGapBase.Add(time.Minute),
	}, []NotificationJob{{Destination: "hooks", Event: "opened", State: JobQueued}})
	if !errors.Is(err, ErrIncidentOpen) {
		t.Fatalf("second OpenIncident error = %v, want ErrIncidentOpen", err)
	}
	if n := countRows(t, db, "incidents"); n != 1 {
		t.Errorf("incidents rows = %d, want 1", n)
	}
	if n := countRows(t, db, "notification_jobs"); n != 1 {
		t.Errorf("notification_jobs rows = %d, want 1 (the rejected incident wrote no job)", n)
	}
	if got := jobsForIncident(t, db, first); len(got) != 1 {
		t.Errorf("first incident jobs = %d, want 1", len(got))
	}
}

// 3. state=resolved filtering happens in SQL BEFORE LIMIT. There are more open
// incidents than the page size and they are NEWER than the resolved ones; a
// naive page-then-filter would return zero resolved rows.
func TestPVGapResolvedFilterBeforeLimit(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	const resolvedCount, openCount = 7, 60
	for i := 0; i < resolvedCount; i++ {
		id := fmt.Sprintf("resolved-%02d", i)
		mustOpenIncident(t, db, Incident{
			ResourceKind: model.KindMonitor,
			ResourceID:   id,
			OpenedAt:     pvGapBase.Add(time.Duration(i) * time.Second),
			ResultClass:  model.ResultUnreachable,
		}, nil)
		if _, err := db.ResolveIncident(ctx, model.KindMonitor, id,
			pvGapBase.Add(2*time.Hour), nil); err != nil {
			t.Fatalf("resolve %s: %v", id, err)
		}
	}
	for i := 0; i < openCount; i++ {
		mustOpenIncident(t, db, Incident{
			ResourceKind: model.KindMonitor,
			ResourceID:   fmt.Sprintf("open-%02d", i),
			OpenedAt:     pvGapBase.Add(time.Hour + time.Duration(i)*time.Second),
			ResultClass:  model.ResultUnreachable,
		}, nil)
	}

	got, err := db.Incidents(ctx, IncidentFilter{ResolvedOnly: true, Limit: 5})
	if err != nil {
		t.Fatalf("Incidents(resolved): %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("resolved page = %d rows, want 5 (open rows newer than the page must not hide them)", len(got))
	}
	for i, in := range got {
		if in.ResolvedAt.IsZero() {
			t.Errorf("row %d is open, want only resolved rows", i)
		}
	}

	// Sanity in the other direction: an open-only page is all open.
	openPage, err := db.Incidents(ctx, IncidentFilter{OpenOnly: true, Limit: 5})
	if err != nil {
		t.Fatalf("Incidents(open): %v", err)
	}
	if len(openPage) != 5 {
		t.Fatalf("open page = %d rows, want 5", len(openPage))
	}
	for i, in := range openPage {
		if !in.ResolvedAt.IsZero() {
			t.Errorf("open row %d is resolved", i)
		}
	}
}
