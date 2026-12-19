package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

func mustOpenIncident(t *testing.T, db *DB, in Incident, jobs []NotificationJob) int64 {
	t.Helper()
	id, err := db.OpenIncident(context.Background(), in, jobs)
	if err != nil {
		t.Fatalf("OpenIncident(%s %s): %v", in.ResourceKind, in.ResourceID, err)
	}
	return id
}

// readJob reads one notification_jobs row through the canonical decoder.
func readJob(t *testing.T, db *DB, id int64) NotificationJob {
	t.Helper()
	j, err := scanJob(db.ReadDB().QueryRowContext(context.Background(),
		`SELECT `+jobColumns+` FROM notification_jobs WHERE id = ?`, id))
	if err != nil {
		t.Fatalf("read notification job %d: %v", id, err)
	}
	return *j
}

func jobsForIncident(t *testing.T, db *DB, incidentID int64) []NotificationJob {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT `+jobColumns+` FROM notification_jobs
		  WHERE incident_id = ? ORDER BY id`, incidentID)
	if err != nil {
		t.Fatalf("query notification jobs of incident %d: %v", incidentID, err)
	}
	defer rows.Close()

	out := make([]NotificationJob, 0)
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			t.Fatalf("scan notification job: %v", err)
		}
		out = append(out, *j)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate notification jobs: %v", err)
	}
	return out
}

// 1. Migration 2 applies on a fresh database after v1, adds exactly the Phase 4
// objects, and a reopen re-applies nothing (§8.4, §16 Phase 4).
func TestIncidentMigrationV2(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")
	pinned := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	db := openClockDBAt(t, path, clock.NewFake(pinned))

	if v, err := db.SchemaVersion(ctx); err != nil || v != len(schemaMigrations) {
		t.Fatalf("SchemaVersion = %d (%v), want %d", v, err, len(schemaMigrations))
	}

	// v1 must still be applied first: the ALTER TABLE statements of v2 depend
	// on the table v1 creates, and every later migration follows in order.
	rows, err := db.ReadDB().QueryContext(ctx,
		`SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	var versions []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			t.Fatalf("scan schema_migrations: %v", err)
		}
		versions = append(versions, v)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close schema_migrations rows: %v", err)
	}
	if want := allMigrationVersions(); !slices.Equal(versions, want) {
		t.Errorf("migration versions = %v, want %v", versions, want)
	}

	appliedBefore := migrationAppliedAt(t, db)
	if appliedBefore != FormatTime(pinned) {
		t.Errorf("v2 applied_at = %q, want the injected clock %q", appliedBefore, FormatTime(pinned))
	}

	// New notification_jobs columns, appended in the frozen order.
	gotCols := columns(t, db, "notification_jobs")
	wantTail := []string{"event", "result_class", "delivered_at", "last_error"}
	if len(gotCols) != 12 || !equal(gotCols[8:], wantTail) {
		t.Errorf("notification_jobs columns = %v, want the v1 columns then %v", gotCols, wantTail)
	}

	// The open-incident guard must be a partial unique index.
	openIdx := schemaDDL(t, db, "index", "incidents_open_uq")
	if !strings.Contains(openIdx, "UNIQUE") || !strings.Contains(openIdx, "WHERE resolved_at IS NULL") {
		t.Errorf("incidents_open_uq is not a partial unique index: %s", openIdx)
	}

	tables := schemaNames(t, db, "table")
	if !tables["silences"] {
		t.Errorf("silences table missing (have %v)", keys(tables))
	}
	indexes := schemaNames(t, db, "index")
	for _, want := range []string{"incidents_open_uq", "incidents_opened_idx", "silences_resource_idx"} {
		if !indexes[want] {
			t.Errorf("index %q missing (have %v)", want, keys(indexes))
		}
	}
	wantSilenceCols := []string{"id", "resource_kind", "resource_id", "created_at", "until_at", "reason"}
	if got := columns(t, db, "silences"); !equal(got, wantSilenceCols) {
		t.Errorf("silences columns = %v, want %v", got, wantSilenceCols)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening an up-to-date database is a no-op.
	db = openClockDBAt(t, path, clock.NewFake(pinned.Add(time.Hour)))
	if v, err := db.SchemaVersion(ctx); err != nil || v != len(schemaMigrations) {
		t.Fatalf("SchemaVersion after reopen = %d (%v), want %d", v, err, len(schemaMigrations))
	}
	if n := countRows(t, db, "schema_migrations"); n != len(schemaMigrations) {
		t.Errorf("schema_migrations rows after reopen = %d, want %d", n, len(schemaMigrations))
	}
	if again := migrationAppliedAt(t, db); again != appliedBefore {
		t.Errorf("v2 applied_at changed on reopen: %q -> %q", appliedBefore, again)
	}
}

// migrationAppliedAt reads the applied_at stamp of migration 2.
func migrationAppliedAt(t *testing.T, db *DB) string {
	t.Helper()
	var applied string
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT applied_at FROM schema_migrations WHERE version = 2`).Scan(&applied); err != nil {
		t.Fatalf("read migration 2 applied_at: %v", err)
	}
	return applied
}

// 2. An incident and its jobs commit in one transaction, ids round-trip, and
// the class is derived on read (§9.1, §9.3).
func TestOpenIncidentWithJobs(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	jobs := []NotificationJob{
		{
			Destination: "hooks", Event: "opened", State: JobQueued,
			Payload: `{"event":"opened"}`, CreatedAt: t0,
			ResultClass: model.ResultConfigError,
		},
		{
			Destination: "script", Event: "opened", CreatedAt: t0.Add(time.Second),
			ResultClass: model.ResultConfigError,
		},
	}
	id := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		OpenedAt:     t0,
		ResultClass:  model.ResultConfigError,
		Cause:        model.CauseCheck,
	}, jobs)

	if id <= 0 {
		t.Fatalf("OpenIncident returned id %d", id)
	}
	for i := range jobs {
		if jobs[i].IncidentID != id {
			t.Errorf("jobs[%d].IncidentID = %d, want %d (the caller's slice must be stamped)",
				i, jobs[i].IncidentID, id)
		}
	}

	got, ok, err := db.OpenIncidentFor(ctx, model.KindMonitor, "api")
	if err != nil || !ok {
		t.Fatalf("OpenIncidentFor = (%v, %v, %v), want the open incident", got, ok, err)
	}
	if got.ID != id || got.ResourceKind != model.KindMonitor || got.ResourceID != "api" {
		t.Errorf("incident identity = %+v, want id %d monitor api", got, id)
	}
	if !got.OpenedAt.Equal(t0) {
		t.Errorf("opened_at = %s, want %s", got.OpenedAt, t0)
	}
	if !got.ResolvedAt.IsZero() || !got.AcknowledgedAt.IsZero() {
		t.Errorf("new incident resolved_at/acknowledged_at = %v/%v, want zero",
			got.ResolvedAt, got.AcknowledgedAt)
	}
	if got.ResultClass != model.ResultConfigError {
		t.Errorf("result_class = %q, want config_error", got.ResultClass)
	}
	if got.Cause != model.CauseCheck {
		t.Errorf("cause = %q, want check", got.Cause)
	}
	if got.Class != incidentClassConfigError {
		t.Errorf("class = %q, want %q", got.Class, incidentClassConfigError)
	}

	stored := jobsForIncident(t, db, id)
	if len(stored) != len(jobs) {
		t.Fatalf("notification jobs = %d, want %d", len(stored), len(jobs))
	}
	for i, want := range jobs {
		if stored[i].Destination != want.Destination || stored[i].Event != want.Event ||
			stored[i].State != JobQueued || stored[i].Payload != want.Payload ||
			!stored[i].CreatedAt.Equal(want.CreatedAt) {
			t.Errorf("job %d = %+v, want destination %q event %q state %q payload %q created_at %s",
				i, stored[i], want.Destination, want.Event, JobQueued, want.Payload, want.CreatedAt)
		}
		if stored[i].ResultClass != model.ResultConfigError {
			t.Errorf("job %d result_class = %q, want config_error", i, stored[i].ResultClass)
		}
		if !stored[i].NextAttemptAt.IsZero() || !stored[i].DeliveredAt.IsZero() || stored[i].LastError != "" {
			t.Errorf("job %d has delivery fields set on creation: %+v", i, stored[i])
		}
	}

	// Class derivation: empty and every other class are target_unreachable.
	webID := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "web", OpenedAt: t0.Add(time.Minute),
	}, nil)
	web, err := db.IncidentByID(ctx, webID)
	if err != nil {
		t.Fatalf("IncidentByID: %v", err)
	}
	if web.ResultClass != "" || web.Class != incidentClassTargetUnreachable {
		t.Errorf("unknown class incident = (result_class %q, class %q), want (\"\", %q)",
			web.ResultClass, web.Class, incidentClassTargetUnreachable)
	}

	unreachableID := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "db", OpenedAt: t0.Add(2 * time.Minute),
		ResultClass: model.ResultUnreachable,
	}, nil)
	unreachable, err := db.IncidentByID(ctx, unreachableID)
	if err != nil {
		t.Fatalf("IncidentByID: %v", err)
	}
	if unreachable.Class != incidentClassTargetUnreachable {
		t.Errorf("unreachable incident class = %q, want %q",
			unreachable.Class, incidentClassTargetUnreachable)
	}
}

// 3. The incident insert and the job inserts really are one transaction: a
// forced job failure leaves no incident behind (§9.1, §9.3).
func TestOpenIncidentAtomicity(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`CREATE TRIGGER force_job_failure BEFORE INSERT ON notification_jobs
			 BEGIN SELECT RAISE(ABORT, 'forced job failure'); END`)
		return err
	}); err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}

	_, err := db.OpenIncident(ctx, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{{Destination: "hooks", Event: "opened"}})
	if err == nil {
		t.Fatal("OpenIncident succeeded while the job INSERT was forced to fail")
	}
	if !strings.Contains(err.Error(), "forced job failure") {
		t.Fatalf("OpenIncident failed for the wrong reason: %v", err)
	}
	if n := countRows(t, db, "incidents"); n != 0 {
		t.Errorf("incidents rows = %d, want 0: the incident leaked out of the failed transaction", n)
	}
	if n := countRows(t, db, "notification_jobs"); n != 0 {
		t.Errorf("notification_jobs rows = %d, want 0", n)
	}
}

// 4. A second open incident for the same resource is ErrIncidentOpen and writes
// no row; closing the first frees the resource (§9.1).
func TestOpenIncidentDeduplicates(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	id := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, nil)

	_, err := db.OpenIncident(ctx, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0.Add(time.Minute),
	}, []NotificationJob{{Destination: "hooks", Event: "opened"}})
	if !errors.Is(err, ErrIncidentOpen) {
		t.Fatalf("second OpenIncident = %v, want ErrIncidentOpen", err)
	}
	if n := countRows(t, db, "incidents"); n != 1 {
		t.Errorf("incidents rows = %d, want 1", n)
	}
	if n := countRows(t, db, "notification_jobs"); n != 0 {
		t.Errorf("notification_jobs rows = %d, want 0: the failed open wrote a job", n)
	}

	// Another kind with the same id is a different resource.
	mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindGroup, ResourceID: "api", OpenedAt: t0,
	}, nil)

	if _, err := db.ResolveIncident(ctx, model.KindMonitor, "api", t0.Add(time.Minute), nil); err != nil {
		t.Fatalf("ResolveIncident: %v", err)
	}
	if got, ok, err := db.OpenIncidentFor(ctx, model.KindMonitor, "api"); err != nil || ok {
		t.Fatalf("OpenIncidentFor after resolve = (%+v, %v, %v), want no open incident", got, ok, err)
	}
	reopened := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api",
		OpenedAt: t0.Add(2 * time.Minute),
	}, nil)
	if reopened == id {
		t.Errorf("reopened incident id = %d, want a new row", reopened)
	}
}

// 5. Resolve closes exactly the open incident and inserts the resolved jobs in
// the same transaction; resolving an absent incident is ErrIncidentNotFound.
func TestResolveIncident(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Minute)

	apiID := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
		ResultClass: model.ResultTimeout, Cause: model.CauseCheck,
	}, nil)
	webID := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "web", OpenedAt: t0,
	}, nil)

	jobs := []NotificationJob{
		{Destination: "hooks", Event: "resolved", CreatedAt: t1},
		{Destination: "script", Event: "resolved", CreatedAt: t1, State: JobQueued},
	}
	resolved, err := db.ResolveIncident(ctx, model.KindMonitor, "api", t1, jobs)
	if err != nil {
		t.Fatalf("ResolveIncident: %v", err)
	}
	if resolved.ID != apiID {
		t.Errorf("resolved id = %d, want %d", resolved.ID, apiID)
	}
	if !resolved.ResolvedAt.Equal(t1) {
		t.Errorf("resolved_at = %s, want %s", resolved.ResolvedAt, t1)
	}
	if resolved.Class != incidentClassTargetUnreachable {
		t.Errorf("resolved class = %q, want target_unreachable", resolved.Class)
	}
	for i := range jobs {
		if jobs[i].IncidentID != apiID {
			t.Errorf("jobs[%d].IncidentID = %d, want %d", i, jobs[i].IncidentID, apiID)
		}
	}
	if stored := jobsForIncident(t, db, apiID); len(stored) != len(jobs) {
		t.Errorf("resolved jobs = %d, want %d", len(stored), len(jobs))
	}
	for i := range jobs {
		if stored := jobsForIncident(t, db, apiID)[i]; stored.Event != "resolved" || stored.IncidentID != apiID {
			t.Errorf("job %d = %+v, want event resolved on incident %d", i, stored, apiID)
		}
	}

	// Only the open row of that resource was closed, and only once.
	if _, ok, err := db.OpenIncidentFor(ctx, model.KindMonitor, "api"); err != nil || ok {
		t.Errorf("api still open after resolve: ok=%v err=%v", ok, err)
	}
	if other, ok, err := db.OpenIncidentFor(ctx, model.KindMonitor, "web"); err != nil || !ok || other.ID != webID {
		t.Errorf("web incident was disturbed by resolving api: (%+v, %v, %v)", other, ok, err)
	}
	if n := countWhere2(t, db, `resource_kind = 'monitor' AND resolved_at IS NULL`); n != 1 {
		t.Errorf("open incidents = %d, want 1 (web)", n)
	}

	if _, err := db.ResolveIncident(ctx, model.KindMonitor, "api", t1.Add(time.Minute), []NotificationJob{
		{Destination: "hooks", Event: "resolved"},
	}); !errors.Is(err, ErrIncidentNotFound) {
		t.Errorf("resolve already-resolved = %v, want ErrIncidentNotFound", err)
	}
	if _, err := db.ResolveIncident(ctx, model.KindMonitor, "nope", t1, nil); !errors.Is(err, ErrIncidentNotFound) {
		t.Errorf("resolve never-opened = %v, want ErrIncidentNotFound", err)
	}
	if n := countRows(t, db, "notification_jobs"); n != len(jobs) {
		t.Errorf("notification_jobs rows = %d, want %d: the failed resolves wrote jobs", n, len(jobs))
	}
}

func countWhere2(t *testing.T, db *DB, where string) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM incidents WHERE `+where).Scan(&n); err != nil {
		t.Fatalf("count incidents where %s: %v", where, err)
	}
	return n
}

// 6. Acknowledgement is idempotent, keeps the first timestamp, and never
// resolves (§9.1).
func TestAcknowledgeIncident(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)

	id := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, nil)

	first, err := db.AcknowledgeIncident(ctx, id, t1)
	if err != nil {
		t.Fatalf("AcknowledgeIncident: %v", err)
	}
	if !first.AcknowledgedAt.Equal(t1) {
		t.Errorf("acknowledged_at = %s, want %s", first.AcknowledgedAt, t1)
	}
	if !first.ResolvedAt.IsZero() {
		t.Errorf("acknowledgement resolved the incident: resolved_at = %s", first.ResolvedAt)
	}

	second, err := db.AcknowledgeIncident(ctx, id, t2)
	if err != nil {
		t.Fatalf("second AcknowledgeIncident: %v", err)
	}
	if !second.AcknowledgedAt.Equal(t1) {
		t.Errorf("acknowledged_at after second ack = %s, want the first %s", second.AcknowledgedAt, t1)
	}

	if _, err := db.AcknowledgeIncident(ctx, 1<<40, t1); !errors.Is(err, ErrIncidentNotFound) {
		t.Errorf("ack of unknown id = %v, want ErrIncidentNotFound", err)
	}
}

// 7. List filters, ordering and bounds (§10.2).
func TestIncidentsList(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t0.Add(2 * time.Minute)

	mustOpenIncident(t, db, Incident{ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0}, nil)
	webID := mustOpenIncident(t, db, Incident{ResourceKind: model.KindMonitor, ResourceID: "web", OpenedAt: t1}, nil)
	mustOpenIncident(t, db, Incident{ResourceKind: model.KindGroup, ResourceID: "frontend", OpenedAt: t2}, nil)
	if _, err := db.ResolveIncident(ctx, model.KindMonitor, "web", t2, nil); err != nil {
		t.Fatalf("resolve web: %v", err)
	}

	all, err := db.Incidents(ctx, IncidentFilter{})
	if err != nil {
		t.Fatalf("Incidents: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("Incidents() = %d rows, want 3", len(all))
	}
	// Newest opened first.
	if all[0].ResourceID != "frontend" || all[1].ResourceID != "web" || all[2].ResourceID != "api" {
		t.Errorf("Incidents order = %s, %s, %s; want frontend, web, api",
			all[0].ResourceID, all[1].ResourceID, all[2].ResourceID)
	}
	if all[1].ID != webID || all[1].ResolvedAt.IsZero() {
		t.Errorf("resolved row = %+v, want id %d with resolved_at set", all[1], webID)
	}

	groups, err := db.Incidents(ctx, IncidentFilter{ResourceKind: model.KindGroup})
	if err != nil {
		t.Fatalf("Incidents(kind=group): %v", err)
	}
	if len(groups) != 1 || groups[0].ResourceID != "frontend" {
		t.Errorf("Incidents(kind=group) = %+v, want only frontend", groups)
	}

	byResource, err := db.Incidents(ctx, IncidentFilter{ResourceID: "api"})
	if err != nil {
		t.Fatalf("Incidents(resource=api): %v", err)
	}
	if len(byResource) != 1 || byResource[0].ResourceID != "api" {
		t.Errorf("Incidents(resource=api) = %+v, want only api", byResource)
	}

	open, err := db.Incidents(ctx, IncidentFilter{OpenOnly: true})
	if err != nil {
		t.Fatalf("Incidents(open): %v", err)
	}
	if len(open) != 2 {
		t.Errorf("Incidents(open) = %d rows, want 2", len(open))
	}
	for _, in := range open {
		if !in.ResolvedAt.IsZero() {
			t.Errorf("open filter returned resolved incident %+v", in)
		}
	}

	window, err := db.Incidents(ctx, IncidentFilter{From: t1, To: t2})
	if err != nil {
		t.Fatalf("Incidents(from,to): %v", err)
	}
	if len(window) != 2 || window[0].ResourceID != "frontend" || window[1].ResourceID != "web" {
		t.Errorf("Incidents(from t1 to t2) = %+v, want [frontend web]", window)
	}

	limited, err := db.Incidents(ctx, IncidentFilter{Limit: 2})
	if err != nil {
		t.Fatalf("Incidents(limit=2): %v", err)
	}
	if len(limited) != 2 {
		t.Errorf("Incidents(limit=2) = %d rows, want 2", len(limited))
	}

	// A non-positive limit means the default page, not "unlimited" and not
	// "nothing" (§8.4).
	def, err := db.Incidents(ctx, IncidentFilter{Limit: -1})
	if err != nil {
		t.Fatalf("Incidents(limit=-1): %v", err)
	}
	if len(def) != 3 {
		t.Errorf("Incidents(limit=-1) = %d rows, want all 3", len(def))
	}

	// Offset pages through the same ordering without repeating rows. A
	// negative offset is clamped to zero, and an offset past the end is an
	// empty page rather than an error (§10.2, D10.9).
	paged, err := db.Incidents(ctx, IncidentFilter{Limit: 2, Offset: 1})
	if err != nil {
		t.Fatalf("Incidents(limit=2, offset=1): %v", err)
	}
	if len(paged) != 2 || paged[0].ResourceID != "web" || paged[1].ResourceID != "api" {
		t.Errorf("Incidents(limit=2, offset=1) = %+v, want [web api]", paged)
	}
	clamped, err := db.Incidents(ctx, IncidentFilter{Limit: 2, Offset: -5})
	if err != nil {
		t.Fatalf("Incidents(limit=2, offset=-5): %v", err)
	}
	if len(clamped) != 2 || clamped[0].ResourceID != "frontend" || clamped[1].ResourceID != "web" {
		t.Errorf("Incidents(limit=2, offset=-5) = %+v, want the first page [frontend web]", clamped)
	}
	if tail, err := db.Incidents(ctx, IncidentFilter{Offset: 10}); err != nil || len(tail) != 0 {
		t.Errorf("Incidents(offset=10) = %d rows (%v), want an empty page", len(tail), err)
	}

	if _, err := db.IncidentByID(ctx, 1<<40); !errors.Is(err, ErrIncidentNotFound) {
		t.Errorf("IncidentByID(unknown) = %v, want ErrIncidentNotFound", err)
	}
}

// 8. PendingJobs returns only due queued jobs, oldest first and bounded.
func TestPendingJobs(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t0.Add(2 * time.Minute)
	now := t1

	id := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: t0},
		{Destination: "hooks", Event: "opened", CreatedAt: t0.Add(time.Second), NextAttemptAt: t1},
		{Destination: "hooks", Event: "opened", CreatedAt: t0.Add(2 * time.Second), NextAttemptAt: t2},
		{Destination: "hooks", Event: "opened", CreatedAt: t0.Add(3 * time.Second), State: JobDelivered},
	})
	stored := jobsForIncident(t, db, id)

	due, err := db.PendingJobs(ctx, now, 10)
	if err != nil {
		t.Fatalf("PendingJobs: %v", err)
	}
	if len(due) != 2 {
		t.Fatalf("PendingJobs = %d jobs, want 2: %+v", len(due), due)
	}
	if due[0].ID != stored[0].ID || due[1].ID != stored[1].ID {
		t.Errorf("PendingJobs order = %d, %d; want oldest first (%d, %d)",
			due[0].ID, due[1].ID, stored[0].ID, stored[1].ID)
	}
	for _, j := range due {
		if j.State != JobQueued {
			t.Errorf("PendingJobs returned state %q", j.State)
		}
	}

	one, err := db.PendingJobs(ctx, now, 1)
	if err != nil {
		t.Fatalf("PendingJobs(limit=1): %v", err)
	}
	if len(one) != 1 || one[0].ID != stored[0].ID {
		t.Errorf("PendingJobs(limit=1) = %+v, want the oldest job", one)
	}
	if none, err := db.PendingJobs(ctx, now, 0); err != nil || len(none) != 0 {
		t.Errorf("PendingJobs(limit=0) = %d rows (%v), want none", len(none), err)
	}

	// A finished job leaves the queue.
	if err := db.FinishJob(ctx, stored[0].ID, JobOutcome{
		State: JobDelivered, DeliveredAt: now, Attempts: 1,
	}); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}
	after, err := db.PendingJobs(ctx, now, 10)
	if err != nil {
		t.Fatalf("PendingJobs after delivery: %v", err)
	}
	if len(after) != 1 || after[0].ID != stored[1].ID {
		t.Errorf("PendingJobs after delivery = %+v, want only the retry job", after)
	}

	// Before its next_attempt_at even the retry job is not due.
	early, err := db.PendingJobs(ctx, t0.Add(-time.Hour), 10)
	if err != nil {
		t.Fatalf("PendingJobs(early): %v", err)
	}
	if len(early) != 0 {
		t.Errorf("PendingJobs(early) = %d jobs, want 0", len(early))
	}
}

// 9. FinishJob records every terminal state, and zero timestamps and an empty
// error become NULL (§9.3).
func TestFinishJob(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t0.Add(2 * time.Minute)

	states := map[string]string{
		JobQueued:      "queued",
		JobDelivered:   "delivered",
		JobFailed:      "failed",
		JobCoalesced:   "coalesced",
		JobSilenced:    "silenced",
		JobRolledUp:    "rolled_up",
		JobRateLimited: "rate_limited",
	}
	for got, want := range states {
		if got != want {
			t.Errorf("job state constant = %q, want %q", got, want)
		}
	}

	id := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{{Destination: "hooks", Event: "opened", CreatedAt: t0}})
	jobID := jobsForIncident(t, db, id)[0].ID

	// A state with no retry, no error and no delivery time clears every field.
	if err := db.FinishJob(ctx, jobID, JobOutcome{State: JobSilenced, Attempts: 1}); err != nil {
		t.Fatalf("FinishJob(silenced): %v", err)
	}
	j := readJob(t, db, jobID)
	if j.State != JobSilenced || j.Attempts != 1 {
		t.Errorf("job after silenced = state %q attempts %d, want silenced/1", j.State, j.Attempts)
	}
	if !j.NextAttemptAt.IsZero() || !j.DeliveredAt.IsZero() || j.LastError != "" {
		t.Errorf("zero outcome fields = %+v, want NULL/none", j)
	}

	// A retry stores the delay and the bounded diagnostic.
	if err := db.FinishJob(ctx, jobID, JobOutcome{
		State: JobFailed, At: t1, Attempts: 2, NextAttemptAt: t2, LastError: "boom",
	}); err != nil {
		t.Fatalf("FinishJob(failed): %v", err)
	}
	j = readJob(t, db, jobID)
	if j.State != JobFailed || j.Attempts != 2 || j.LastError != "boom" {
		t.Errorf("job after failed = state %q attempts %d last_error %q", j.State, j.Attempts, j.LastError)
	}
	if !j.NextAttemptAt.Equal(t2) {
		t.Errorf("next_attempt_at = %s, want %s", j.NextAttemptAt, t2)
	}
	if !j.DeliveredAt.IsZero() {
		t.Errorf("delivered_at = %s, want NULL for a failure", j.DeliveredAt)
	}

	// A delivery stores delivered_at and clears the retry schedule.
	if err := db.FinishJob(ctx, jobID, JobOutcome{
		State: JobDelivered, At: t1, Attempts: 2, LastError: "previous", DeliveredAt: t2,
	}); err != nil {
		t.Fatalf("FinishJob(delivered): %v", err)
	}
	j = readJob(t, db, jobID)
	if !j.DeliveredAt.Equal(t2) {
		t.Errorf("delivered_at = %s, want %s", j.DeliveredAt, t2)
	}
	if !j.NextAttemptAt.IsZero() {
		t.Errorf("next_attempt_at = %s, want NULL after delivery", j.NextAttemptAt)
	}
	if j.LastError != "previous" {
		t.Errorf("last_error = %q, want the supplied value", j.LastError)
	}

	if err := db.FinishJob(ctx, jobID, JobOutcome{}); err == nil {
		t.Error("FinishJob accepted an empty state")
	}
}

// 10. AttemptsSince counts attempts per destination and result_class; LastDelivery
// is the newest delivered_at, so a failed attempt is not a delivery (§9.3).
func TestAttemptsSinceAndLastDelivery(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t0.Add(2 * time.Minute)
	t3 := t0.Add(3 * time.Minute)
	t4 := t0.Add(4 * time.Minute)
	clk := clock.NewFake(t0)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clk)

	inc1 := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: t0, ResultClass: model.ResultConfigError},
		{Destination: "hooks", Event: "opened", CreatedAt: t0, ResultClass: model.ResultUnreachable},
		{Destination: "script", Event: "opened", CreatedAt: t0, ResultClass: model.ResultConfigError},
	})
	inc2 := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "web", OpenedAt: t1,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: t1, ResultClass: model.ResultConfigError},
	})

	jobs1 := jobsForIncident(t, db, inc1)
	jobs2 := jobsForIncident(t, db, inc2)
	for jobID, at := range map[int64]time.Time{
		jobs1[0].ID: t1,
		jobs1[1].ID: t2,
		jobs1[2].ID: t3,
		jobs2[0].ID: t4,
	} {
		clk.SetWall(at)
		if _, _, err := db.ReserveAttempt(ctx, jobID, 0, 0, 0, 0); err != nil {
			t.Fatalf("ReserveAttempt(%d): %v", jobID, err)
		}
		if err := db.FinishJob(ctx, jobID, JobOutcome{
			State: JobDelivered, DeliveredAt: at, Attempts: 1,
		}); err != nil {
			t.Fatalf("FinishJob(%d): %v", jobID, err)
		}
	}

	cases := []struct {
		dest  string
		class model.ResultClass
		since time.Time
		want  int
	}{
		{"hooks", model.ResultConfigError, t0, 2},
		{"hooks", model.ResultConfigError, t3, 1}, // only t4
		{"hooks", model.ResultUnreachable, t0, 1},
		{"script", model.ResultConfigError, t0, 1},
		{"hooks", model.ResultTimeout, t0, 0},
		{"nobody", model.ResultConfigError, t0, 0},
	}
	for _, c := range cases {
		got, err := db.AttemptsSince(ctx, c.dest, c.class, c.since)
		if err != nil {
			t.Fatalf("AttemptsSince(%s, %s, %s): %v", c.dest, c.class, c.since, err)
		}
		if got != c.want {
			t.Errorf("AttemptsSince(%s, %s, since %s) = %d, want %d",
				c.dest, c.class, c.since, got, c.want)
		}
	}

	// The window key is (destination, incident, event): a delivery for another
	// incident, or another event type, must not satisfy this lookup.
	if last, ok, err := db.LastDelivery(ctx, DeliveryKey{Destination: "hooks", IncidentID: inc1, Event: "opened"}); err != nil || !ok || !last.Equal(t2) {
		t.Errorf("LastDelivery(hooks,%d,opened) = (%s, %v, %v), want (%s, true, nil)", inc1, last, ok, err, t2)
	}
	if last, ok, err := db.LastDelivery(ctx, DeliveryKey{Destination: "hooks", IncidentID: inc2, Event: "opened"}); err != nil || !ok || !last.Equal(t4) {
		t.Errorf("LastDelivery(hooks,%d,opened) = (%s, %v, %v), want (%s, true, nil)", inc2, last, ok, err, t4)
	}
	if last, ok, err := db.LastDelivery(ctx, DeliveryKey{Destination: "script", IncidentID: inc1, Event: "opened"}); err != nil || !ok || !last.Equal(t3) {
		t.Errorf("LastDelivery(script,%d,opened) = (%s, %v, %v), want (%s, true, nil)", inc1, last, ok, err, t3)
	}
	if last, ok, err := db.LastDelivery(ctx, DeliveryKey{Destination: "hooks", IncidentID: inc1, Event: "resolved"}); err != nil || ok || !last.IsZero() {
		t.Errorf("LastDelivery(hooks,%d,resolved) = (%s, %v, %v), want zero/false/nil", inc1, last, ok, err)
	}
	if last, ok, err := db.LastDelivery(ctx, DeliveryKey{Destination: "nobody", IncidentID: inc1, Event: "opened"}); err != nil || ok || !last.IsZero() {
		t.Errorf("LastDelivery(nobody) = (%s, %v, %v), want zero/false/nil", last, ok, err)
	}
}

// 11. Silences: creation rules, active vs expired filtering, lookup and
// deletion (§9.1).
func TestSilences(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))

	// CreatedAt defaults to the injected clock, not the machine clock (D23).
	activeID, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		Until:        base.Add(time.Hour),
		Reason:       "maintenance",
	})
	if err != nil {
		t.Fatalf("CreateSilence(active): %v", err)
	}

	expiredID, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		CreatedAt:    base.Add(-2 * time.Hour),
		Until:        base.Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateSilence(expired): %v", err)
	}

	active, err := db.Silences(ctx, base, false, 10)
	if err != nil {
		t.Fatalf("Silences(active): %v", err)
	}
	if len(active) != 1 || active[0].ID != activeID {
		t.Fatalf("Silences(active) = %+v, want only the active silence", active)
	}
	if !active[0].CreatedAt.Equal(base) {
		t.Errorf("created_at = %s, want the injected clock %s", active[0].CreatedAt, base)
	}
	if !active[0].Until.Equal(base.Add(time.Hour)) || active[0].Reason != "maintenance" {
		t.Errorf("silence = %+v, want until %s reason maintenance", active[0], base.Add(time.Hour))
	}

	all, err := db.Silences(ctx, base, true, 10)
	if err != nil {
		t.Fatalf("Silences(includeExpired): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("Silences(includeExpired) = %d rows, want 2", len(all))
	}
	// Newest created first.
	if all[0].ID != activeID || all[1].ID != expiredID {
		t.Errorf("Silences order = %d, %d; want newest created first (%d, %d)",
			all[0].ID, all[1].ID, activeID, expiredID)
	}

	// A zero activeAt cannot express "active", so every row is returned.
	if z, err := db.Silences(ctx, time.Time{}, false, 10); err != nil || len(z) != 2 {
		t.Errorf("Silences(zero activeAt) = %d rows (%v), want 2", len(z), err)
	}

	// until_at is exclusive.
	if got, ok, err := db.ActiveSilence(ctx, model.KindMonitor, "api", base.Add(time.Hour)); err != nil || ok {
		t.Errorf("ActiveSilence at until_at = (%+v, %v, %v), want none", got, ok, err)
	}
	if got, ok, err := db.ActiveSilence(ctx, model.KindMonitor, "api", base.Add(59*time.Minute)); err != nil || !ok || got.ID != activeID {
		t.Errorf("ActiveSilence before until_at = (%+v, %v, %v), want %d", got, ok, err, activeID)
	}
	if got, ok, err := db.ActiveSilence(ctx, model.KindGroup, "api", base); err != nil || ok {
		t.Errorf("ActiveSilence for another kind = (%+v, %v, %v), want none", got, ok, err)
	}

	// Time alone controls expiry: an explicit past silence never matches now.
	if got, ok, err := db.ActiveSilence(ctx, model.KindMonitor, "api", base); err != nil || !ok || got.ID != activeID {
		t.Errorf("ActiveSilence at base = (%+v, %v, %v), want %d", got, ok, err, activeID)
	}

	// Creation rules: Until is required and strictly after CreatedAt.
	if _, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor, ResourceID: "api",
	}); err == nil {
		t.Error("CreateSilence accepted a zero until")
	}
	if _, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor, ResourceID: "api",
		CreatedAt: base, Until: base,
	}); err == nil {
		t.Error("CreateSilence accepted until == created_at")
	}
	if _, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor, ResourceID: "api",
		CreatedAt: base, Until: base.Add(-time.Second),
	}); err == nil {
		t.Error("CreateSilence accepted until before created_at")
	}

	// Delete is exact; a second delete or an unknown id is ErrSilenceNotFound.
	if err := db.DeleteSilence(ctx, activeID); err != nil {
		t.Fatalf("DeleteSilence: %v", err)
	}
	if err := db.DeleteSilence(ctx, activeID); !errors.Is(err, ErrSilenceNotFound) {
		t.Errorf("second DeleteSilence = %v, want ErrSilenceNotFound", err)
	}
	if err := db.DeleteSilence(ctx, 1<<40); !errors.Is(err, ErrSilenceNotFound) {
		t.Errorf("DeleteSilence(unknown) = %v, want ErrSilenceNotFound", err)
	}
	if left, err := db.Silences(ctx, time.Time{}, true, 10); err != nil || len(left) != 1 || left[0].ID != expiredID {
		t.Errorf("silences after delete = %+v (%v), want only the expired row", left, err)
	}
}

// TestActiveSilencePrefersTheLongestUntil covers overlapping silences: the
// lookup must answer with the silence that covers the instant longest, not the
// one created most recently. A short silence recorded after a long one would
// otherwise hide the long one for every read that happens to land in the short
// window, and the dispatcher would deliver through a silence that still covers
// the instant.
func TestActiveSilencePrefersTheLongestUntil(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))

	// The older silence runs longest; the newer one is created later but ends
	// first.
	longID, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		CreatedAt:    base.Add(-2 * time.Hour),
		Until:        base.Add(3 * time.Hour),
		Reason:       "long",
	})
	if err != nil {
		t.Fatalf("CreateSilence(long): %v", err)
	}
	if _, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		CreatedAt:    base,
		Until:        base.Add(time.Hour),
		Reason:       "short",
	}); err != nil {
		t.Fatalf("CreateSilence(short): %v", err)
	}

	if got, ok, err := db.ActiveSilence(ctx, model.KindMonitor, "api", base); err != nil || !ok || got.ID != longID {
		t.Fatalf("ActiveSilence with an older longer silence = (%+v, %v, %v), want the long one %d", got, ok, err, longID)
	}

	// Once the long one is the only row still covering the instant, it is still
	// the answer: the choice is by until_at, not by creation order.
	if got, ok, err := db.ActiveSilence(ctx, model.KindMonitor, "api", base.Add(90*time.Minute)); err != nil || !ok || got.ID != longID {
		t.Errorf("ActiveSilence after the short one expired = (%+v, %v, %v), want the long one %d", got, ok, err, longID)
	}
	// Past every until_at nothing covers the instant.
	if got, ok, err := db.ActiveSilence(ctx, model.KindMonitor, "api", base.Add(3*time.Hour)); err != nil || ok {
		t.Errorf("ActiveSilence past every until = (%+v, %v, %v), want none", got, ok, err)
	}
}

// TestSilencesPage covers the offset-aware silence listing: pages follow the
// same newest-first order, a negative offset is clamped to zero, and an offset
// past the end is an empty page rather than an error. Silences stays the
// offset-0 wrapper (§10.2, D10.9).
func TestSilencesPage(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))

	// ids[0] is the newest row.
	var ids []int64
	for i := 0; i < 3; i++ {
		id, err := db.CreateSilence(ctx, Silence{
			ResourceKind: model.KindMonitor,
			ResourceID:   "api",
			CreatedAt:    base.Add(-time.Duration(i) * time.Minute),
			Until:        base.Add(time.Hour),
			Reason:       "page-" + strconv.Itoa(i),
		})
		if err != nil {
			t.Fatalf("CreateSilence(%d): %v", i, err)
		}
		ids = append(ids, id)
	}

	first, err := db.SilencesPage(ctx, SilenceFilter{IncludeExpired: true, Limit: 2})
	if err != nil {
		t.Fatalf("SilencesPage(limit=2, offset=0): %v", err)
	}
	if len(first) != 2 || first[0].ID != ids[0] || first[1].ID != ids[1] {
		t.Errorf("SilencesPage(limit=2, offset=0) = %+v, want [%d %d]", first, ids[0], ids[1])
	}

	second, err := db.SilencesPage(ctx, SilenceFilter{IncludeExpired: true, Limit: 2, Offset: 2})
	if err != nil {
		t.Fatalf("SilencesPage(limit=2, offset=2): %v", err)
	}
	if len(second) != 1 || second[0].ID != ids[2] {
		t.Errorf("SilencesPage(limit=2, offset=2) = %+v, want only %d", second, ids[2])
	}

	// A negative offset is the first page, not an error.
	clamped, err := db.SilencesPage(ctx, SilenceFilter{IncludeExpired: true, Limit: 2, Offset: -3})
	if err != nil {
		t.Fatalf("SilencesPage(offset=-3): %v", err)
	}
	if len(clamped) != 2 || clamped[0].ID != ids[0] || clamped[1].ID != ids[1] {
		t.Errorf("SilencesPage(offset=-3) = %+v, want the first page", clamped)
	}

	if tail, err := db.SilencesPage(ctx, SilenceFilter{IncludeExpired: true, Limit: 2, Offset: 10}); err != nil || len(tail) != 0 {
		t.Errorf("SilencesPage(offset=10) = %d rows (%v), want an empty page", len(tail), err)
	}

	// Silences is exactly the offset-0 wrapper.
	wrapper, err := db.Silences(ctx, time.Time{}, true, 2)
	if err != nil {
		t.Fatalf("Silences: %v", err)
	}
	if len(wrapper) != len(first) || wrapper[0].ID != first[0].ID || wrapper[1].ID != first[1].ID {
		t.Errorf("Silences = %+v, want the SilencesPage(offset=0) rows %+v", wrapper, first)
	}
}

// SilenceByID reads one silence by id and matches the listing row exactly. An
// unknown id is (nil, nil); a closed database is an error.
func TestSilenceByID(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))

	activeID, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		Until:        base.Add(time.Hour),
		Reason:       "maintenance",
	})
	if err != nil {
		t.Fatalf("CreateSilence(active): %v", err)
	}
	expiredID, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindGroup,
		ResourceID:   "edge",
		CreatedAt:    base.Add(-2 * time.Hour),
		Until:        base.Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateSilence(expired): %v", err)
	}

	all, err := db.Silences(ctx, time.Time{}, true, 10)
	if err != nil {
		t.Fatalf("Silences: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("Silences = %d rows, want 2", len(all))
	}
	for _, want := range all {
		got, err := db.SilenceByID(ctx, want.ID)
		if err != nil {
			t.Fatalf("SilenceByID(%d): %v", want.ID, err)
		}
		if got == nil {
			t.Fatalf("SilenceByID(%d) = nil, want a row", want.ID)
		}
		if got.ID != want.ID ||
			got.ResourceKind != want.ResourceKind ||
			got.ResourceID != want.ResourceID ||
			got.Reason != want.Reason ||
			!got.CreatedAt.Equal(want.CreatedAt) ||
			!got.Until.Equal(want.Until) {
			t.Errorf("SilenceByID(%d) = %+v, want listing row %+v", want.ID, got, want)
		}
	}
	// Expired rows are still readable: the read does not filter on until_at.
	if got, err := db.SilenceByID(ctx, expiredID); err != nil || got == nil || got.ID != expiredID {
		t.Errorf("SilenceByID(expired %d) = (%+v, %v), want the row", expiredID, got, err)
	}
	// An id that was never inserted is (nil, nil), not an error.
	if got, err := db.SilenceByID(ctx, activeID+expiredID+1<<20); err != nil || got != nil {
		t.Errorf("SilenceByID(unknown) = (%+v, %v), want (nil, nil)", got, err)
	}

	// A closed database surfaces an error rather than a nil row.
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got, err := db.SilenceByID(ctx, activeID); err == nil {
		t.Errorf("SilenceByID on closed DB = (%+v, nil), want an error", got)
	}
}

// Ensure a NULL incident_id is readable as zero: notification_jobs.incident_id
// is nullable in v1 and the decoder must not turn NULL into a failure.
func TestScanJobNullIncidentID(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	var id int64
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO notification_jobs (incident_id, destination, state, created_at)
			 VALUES (NULL, 'hooks', ?, ?)`, JobQueued, "2026-10-18T12:00:00Z")
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	}); err != nil {
		t.Fatalf("insert job without incident: %v", err)
	}
	if j := readJob(t, db, id); j.IncidentID != 0 {
		t.Errorf("IncidentID = %d, want 0 for NULL", j.IncidentID)
	}
}

// An opened-event payload is rendered before the incident id exists, so the
// store stamps the real id into the durable payload in the same transaction
// (§9.3): a persisted job must never disagree with notification_jobs.incident_id.
func TestOpenIncidentStampsPayloadIncidentID(t *testing.T) {
	db := openTempDB(t)
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	jobs := []NotificationJob{
		{
			Destination: "hooks", Event: "opened", State: JobQueued,
			Payload:     `{"event":"opened","incident_id":0,"resource":{"id":"api"}}`,
			CreatedAt:   t0,
			ResultClass: model.ResultUnreachable,
		},
		{
			// No incident_id key: the stamp must leave it alone.
			Destination: "plain", Event: "opened", State: JobQueued,
			Payload:   `{"event":"opened"}`,
			CreatedAt: t0,
		},
		{
			// Not JSON at all: left alone, never a failed insert.
			Destination: "raw", Event: "opened", State: JobQueued,
			Payload:   `not json`,
			CreatedAt: t0,
		},
	}
	id := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, jobs)

	stored := jobsForIncident(t, db, id)
	if len(stored) != len(jobs) {
		t.Fatalf("stored jobs = %d, want %d", len(stored), len(jobs))
	}
	want := `"incident_id":` + strconv.FormatInt(id, 10)
	if !strings.Contains(stored[0].Payload, want) {
		t.Errorf("stored payload %q does not carry the real incident id (%s)", stored[0].Payload, want)
	}
	if stored[1].Payload != `{"event":"opened"}` {
		t.Errorf("payload without incident_id was rewritten: %q", stored[1].Payload)
	}
	if stored[2].Payload != "not json" {
		t.Errorf("non-JSON payload was rewritten: %q", stored[2].Payload)
	}
}

// TestIncidentsVisibilityFilter covers D11.5: the caller's resource set is part
// of the query, so LIMIT already counts only visible rows. A page of newer
// inaccessible rows must not hide an older visible one.
func TestIncidentsVisibilityFilter(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	// A thousand inaccessible incidents, every one newer than the visible row.
	for i := 0; i < 1000; i++ {
		mustOpenIncident(t, db, Incident{
			ResourceKind: model.KindMonitor,
			ResourceID:   "hidden-" + strconv.Itoa(i),
			OpenedAt:     t0.Add(time.Duration(i) * time.Second),
		}, nil)
	}
	visibleID := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "visible", OpenedAt: t0,
	}, nil)

	page, err := db.Incidents(ctx, IncidentFilter{
		Visible: []model.ResourceRef{{Kind: model.KindMonitor, ID: "visible"}},
		Limit:   1,
	})
	if err != nil {
		t.Fatalf("Incidents(visible, limit=1): %v", err)
	}
	if len(page) != 1 || page[0].ID != visibleID {
		t.Fatalf("Incidents(visible, limit=1) = %+v, want the visible row %d", page, visibleID)
	}

	// The kind is part of the identity: a group ref names no monitor incident.
	wrongKind, err := db.Incidents(ctx, IncidentFilter{
		Visible: []model.ResourceRef{{Kind: model.KindGroup, ID: "visible"}},
		Limit:   1,
	})
	if err != nil {
		t.Fatalf("Incidents(wrong kind): %v", err)
	}
	if len(wrongKind) != 0 {
		t.Errorf("Incidents(wrong kind) = %+v, want none: the kind disambiguates ids", wrongKind)
	}

	// An empty non-nil set is "nothing is visible", not "no constraint": a
	// caller with no granted resources must get an empty page.
	none, err := db.Incidents(ctx, IncidentFilter{Visible: []model.ResourceRef{}, Limit: 1})
	if err != nil {
		t.Fatalf("Incidents(empty visible set): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("Incidents(empty visible set) = %d rows, want none", len(none))
	}

	// AllVisible keeps the whole set, including when a stale slice is present.
	all, err := db.Incidents(ctx, IncidentFilter{
		AllVisible: true,
		Visible:    []model.ResourceRef{},
		Limit:      2,
	})
	if err != nil {
		t.Fatalf("Incidents(all visible): %v", err)
	}
	if len(all) != 2 || all[0].ResourceID != "hidden-999" {
		t.Errorf("Incidents(all visible) = %+v, want the newest page", all)
	}
}

// visibleMonitorRefs builds n monitor refs named "<prefix><i>".
func visibleMonitorRefs(prefix string, n int) []model.ResourceRef {
	refs := make([]model.ResourceRef, 0, n)
	for i := 0; i < n; i++ {
		refs = append(refs, model.ResourceRef{Kind: model.KindMonitor, ID: prefix + strconv.Itoa(i)})
	}
	return refs
}

// TestIncidentsVisibilityManyRefs covers D12.5: 16,400 visible resources bind
// two parameters each under the pair encoding (32,800), past SQLite's 32,766
// variable limit, so the listing failed with "too many SQL variables". One text
// parameter per ref stays inside the budget and still returns the visible row.
func TestIncidentsVisibilityManyRefs(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "hidden", OpenedAt: t0.Add(time.Minute),
	}, nil)
	visibleID := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "res-12345", OpenedAt: t0,
	}, nil)

	page, err := db.Incidents(ctx, IncidentFilter{Visible: visibleMonitorRefs("res-", 16400), Limit: 10})
	if err != nil {
		t.Fatalf("Incidents(16,400 refs): %v", err)
	}
	if len(page) != 1 || page[0].ID != visibleID {
		t.Errorf("Incidents(16,400 refs) = %+v, want only the visible row %d", page, visibleID)
	}
}

// TestIncidentsVisibilityChunkBoundary exercises the per-statement bound: more
// refs than one statement can bind are queried in chunks, and the merged page
// keeps the documented order and offset. The newest visible row lives in the
// second chunk, and the oldest ref is repeated there, so the merge must both
// order the chunks and dedupe the same incident.
func TestIncidentsVisibilityChunkBoundary(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	firstID := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "chunk-0", OpenedAt: t0.Add(time.Minute),
	}, nil)
	lastID := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "chunk-20000", OpenedAt: t0,
	}, nil)
	mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "chunk-other", OpenedAt: t0.Add(2 * time.Minute),
	}, nil)

	refs := visibleMonitorRefs("chunk-", 20000)
	// The second chunk holds one ref: a visible row, and a duplicate of the
	// first chunk's ref, which must not duplicate its incident.
	refs = append(refs, model.ResourceRef{Kind: model.KindMonitor, ID: "chunk-20000"})
	refs = append(refs, model.ResourceRef{Kind: model.KindMonitor, ID: "chunk-0"})

	page, err := db.Incidents(ctx, IncidentFilter{Visible: refs, Limit: 10})
	if err != nil {
		t.Fatalf("Incidents(%d refs): %v", len(refs), err)
	}
	if len(page) != 2 || page[0].ID != firstID || page[1].ID != lastID {
		t.Errorf("Incidents(%d refs) = %+v, want [%d %d] merged in opened_at order",
			len(refs), page, firstID, lastID)
	}

	// The offset applies after the merge, not per chunk.
	second, err := db.Incidents(ctx, IncidentFilter{Visible: refs, Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("Incidents(%d refs, offset=1): %v", len(refs), err)
	}
	if len(second) != 1 || second[0].ID != lastID {
		t.Errorf("Incidents(%d refs, offset=1) = %+v, want [%d]", len(refs), second, lastID)
	}
}

// TestSilencesPageVisibilityManyRefs is the silence listing's counterpart of
// TestIncidentsVisibilityManyRefs: the same 16,400 refs used to exceed the
// SQLite variable limit.
func TestSilencesPageVisibilityManyRefs(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	if _, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor, ResourceID: "hidden",
		CreatedAt: base.Add(time.Minute), Until: base.Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateSilence(hidden): %v", err)
	}
	visibleID, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor, ResourceID: "res-12345",
		CreatedAt: base, Until: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateSilence(visible): %v", err)
	}

	page, err := db.SilencesPage(ctx, SilenceFilter{Visible: visibleMonitorRefs("res-", 16400), Limit: 10})
	if err != nil {
		t.Fatalf("SilencesPage(16,400 refs): %v", err)
	}
	if len(page) != 1 || page[0].ID != visibleID {
		t.Errorf("SilencesPage(16,400 refs) = %+v, want only the visible row %d", page, visibleID)
	}
}

// TestSilencesPageVisibilityChunkBoundary merges chunks in created_at order and
// applies the offset to the merged page.
func TestSilencesPageVisibilityChunkBoundary(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	create := func(resource string, createdAt time.Time) int64 {
		t.Helper()
		id, err := db.CreateSilence(ctx, Silence{
			ResourceKind: model.KindMonitor, ResourceID: resource,
			CreatedAt: createdAt, Until: base.Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("CreateSilence(%s): %v", resource, err)
		}
		return id
	}
	newestID := create("chunk-0", base.Add(time.Minute))
	oldestID := create("chunk-20000", base)
	create("chunk-other", base.Add(2*time.Minute))

	refs := visibleMonitorRefs("chunk-", 20000)
	refs = append(refs, model.ResourceRef{Kind: model.KindMonitor, ID: "chunk-20000"})
	refs = append(refs, model.ResourceRef{Kind: model.KindMonitor, ID: "chunk-0"})

	page, err := db.SilencesPage(ctx, SilenceFilter{Visible: refs, Limit: 10})
	if err != nil {
		t.Fatalf("SilencesPage(%d refs): %v", len(refs), err)
	}
	if len(page) != 2 || page[0].ID != newestID || page[1].ID != oldestID {
		t.Errorf("SilencesPage(%d refs) = %+v, want [%d %d] merged in created_at order",
			len(refs), page, newestID, oldestID)
	}

	second, err := db.SilencesPage(ctx, SilenceFilter{Visible: refs, Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("SilencesPage(%d refs, offset=1): %v", len(refs), err)
	}
	if len(second) != 1 || second[0].ID != oldestID {
		t.Errorf("SilencesPage(%d refs, offset=1) = %+v, want [%d]", len(refs), second, oldestID)
	}
}

// TestSilencesPageVisibilityFilter covers the same SQL clause on the silence
// listing: one already-bounded page is visible-only, and an empty set matches
// nothing.
func TestSilencesPageVisibilityFilter(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))

	// The visible silence is the oldest row: hidden ones are newer.
	for i := 0; i < 3; i++ {
		if _, err := db.CreateSilence(ctx, Silence{
			ResourceKind: model.KindMonitor,
			ResourceID:   "hidden-" + strconv.Itoa(i),
			CreatedAt:    base.Add(-time.Duration(i) * time.Minute),
			Until:        base.Add(time.Hour),
		}); err != nil {
			t.Fatalf("CreateSilence(hidden-%d): %v", i, err)
		}
	}
	visibleID, err := db.CreateSilence(ctx, Silence{
		ResourceKind: model.KindMonitor,
		ResourceID:   "visible",
		CreatedAt:    base.Add(-time.Hour),
		Until:        base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateSilence(visible): %v", err)
	}

	page, err := db.SilencesPage(ctx, SilenceFilter{
		Visible: []model.ResourceRef{{Kind: model.KindMonitor, ID: "visible"}},
		Limit:   1,
	})
	if err != nil {
		t.Fatalf("SilencesPage(visible, limit=1): %v", err)
	}
	if len(page) != 1 || page[0].ID != visibleID {
		t.Fatalf("SilencesPage(visible, limit=1) = %+v, want the visible row %d", page, visibleID)
	}

	none, err := db.SilencesPage(ctx, SilenceFilter{Visible: []model.ResourceRef{}, Limit: 1})
	if err != nil {
		t.Fatalf("SilencesPage(empty visible set): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("SilencesPage(empty visible set) = %d rows, want none", len(none))
	}

	all, err := db.SilencesPage(ctx, SilenceFilter{AllVisible: true, Limit: 2})
	if err != nil {
		t.Fatalf("SilencesPage(all visible): %v", err)
	}
	if len(all) != 2 || all[0].ResourceID != "hidden-0" {
		t.Errorf("SilencesPage(all visible) = %+v, want the newest page", all)
	}
}

// TestCreateSilenceRoundsUntilAndBoundsYear verifies CreateSilence rounds
// fractional Until values up to the next whole UTC second and rejects values
// that round past year 9999.
func TestCreateSilenceRoundsUntilAndBoundsYear(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clock.NewFake(base))

	mono := time.Now()
	mono = mono.Add(time.Duration(-mono.Nanosecond()) + 250*time.Millisecond)
	monoWhole := mono.Add(-250 * time.Millisecond)
	if !strings.Contains(mono.String(), "m=") || !strings.Contains(monoWhole.String(), "m=") {
		t.Fatalf("expected monotonic clock readings on %q and %q", mono, monoWhole)
	}
	if ceiled := CeilTime(monoWhole); ceiled.Location() != time.UTC || strings.Contains(ceiled.String(), "m=") ||
		!ceiled.Equal(monoWhole.UTC()) {
		t.Errorf("CeilTime(%q) = %q, want whole UTC without monotonic clock", monoWhole, ceiled)
	}
	if ceiled := CeilTime(mono); ceiled.Location() != time.UTC || strings.Contains(ceiled.String(), "m=") ||
		!ceiled.Equal(monoWhole.UTC().Add(time.Second)) {
		t.Errorf("CeilTime(%q) = %q, want UTC rounded up without monotonic clock", mono, ceiled)
	}

	tests := []struct {
		name      string
		createdAt time.Time
		until     time.Time
		wantAt    time.Time
		wantUntil time.Time
	}{
		{
			name:      "same-second fractional until rounds past truncated created_at",
			createdAt: base.Add(800 * time.Millisecond),
			until:     base.Add(900 * time.Millisecond),
			wantAt:    base,
			wantUntil: base.Add(time.Second),
		},
		{
			name:      "fractional until rounds up to next whole second",
			createdAt: base,
			until:     base.Add(5*time.Second + 100*time.Millisecond),
			wantAt:    base,
			wantUntil: base.Add(6 * time.Second),
		},
		{
			name:      "exact year 9999 maximum is accepted",
			createdAt: base,
			until:     time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
			wantAt:    base,
			wantUntil: time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		},
		{
			name:      "positive offset rounds in UTC and stays within year 9999",
			createdAt: time.Date(2026, 10, 18, 14, 0, 0, 800_000_000, time.FixedZone("UTC+2", 2*3600)),
			until:     time.Date(9999, 12, 31, 23, 59, 59, 100_000_000, time.FixedZone("UTC+1", 3600)),
			wantAt:    base,
			wantUntil: time.Date(9999, 12, 31, 23, 0, 0, 0, time.UTC),
		},
		{
			name:      "monotonic clock readings are stripped on UTC storage",
			createdAt: mono,
			until:     mono.Add(100 * time.Millisecond),
			wantAt:    monoWhole.UTC().Round(0),
			wantUntil: monoWhole.UTC().Round(0).Add(time.Second),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, err := db.CreateSilence(ctx, Silence{
				ResourceKind: model.KindMonitor,
				ResourceID:   "api",
				CreatedAt:    tc.createdAt,
				Until:        tc.until,
			})
			if err != nil {
				t.Fatalf("CreateSilence: %v", err)
			}
			got, err := db.SilenceByID(ctx, id)
			if err != nil {
				t.Fatalf("SilenceByID(%d): %v", id, err)
			}
			if got == nil {
				t.Fatalf("SilenceByID(%d) = nil, want row", id)
			}
			if !got.CreatedAt.Equal(tc.wantAt) {
				t.Errorf("created_at = %s, want %s", got.CreatedAt, tc.wantAt)
			}
			if !got.Until.Equal(tc.wantUntil) {
				t.Errorf("until = %s, want %s", got.Until, tc.wantUntil)
			}
			if got.CreatedAt.Location() != time.UTC || strings.Contains(got.CreatedAt.String(), "m=") {
				t.Errorf("created_at = %q, want UTC without monotonic clock", got.CreatedAt)
			}
			if got.Until.Location() != time.UTC || strings.Contains(got.Until.String(), "m=") {
				t.Errorf("until = %q, want UTC without monotonic clock", got.Until)
			}
		})
	}

	before := countRows(t, db, "silences")
	for _, until := range []time.Time{
		time.Date(9999, 12, 31, 23, 59, 59, 1, time.UTC),
		time.Date(9999, 12, 31, 23, 59, 59, 0, time.FixedZone("UTC-1", -3600)),
		time.Date(9999, 12, 31, 23, 59, 59, 1, time.FixedZone("UTC-1", -3600)),
		time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		if _, err := db.CreateSilence(ctx, Silence{
			ResourceKind: model.KindMonitor,
			ResourceID:   "api",
			CreatedAt:    base,
			Until:        until,
		}); err == nil {
			t.Errorf("CreateSilence(until=%s) succeeded, want error exceeding 9999-12-31T23:59:59Z", until)
		} else if !strings.Contains(err.Error(), "9999-12-31T23:59:59Z") {
			t.Errorf("CreateSilence(until=%s) error = %q, want mention of 9999-12-31T23:59:59Z", until, err)
		}
	}
	if after := countRows(t, db, "silences"); after != before {
		t.Errorf("silences rows after rejected creates = %d, want %d", after, before)
	}

	t.Run("same-second non-after until is rejected", func(t *testing.T) {
		fracBase := base.Add(800 * time.Millisecond)
		fracDB := openClockDBAt(t, filepath.Join(t.TempDir(), "frac.db"), clock.NewFake(fracBase))
		for _, tc := range []struct {
			name      string
			createdAt time.Time
			until     time.Time
		}{
			{
				name:      "same-second earlier fractional until",
				createdAt: fracBase,
				until:     base.Add(100 * time.Millisecond),
			},
			{
				name:      "same-second equal fractional until",
				createdAt: fracBase,
				until:     fracBase,
			},
			{
				name:  "zero created_at with fractional clock and earlier until",
				until: base.Add(500 * time.Millisecond),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := fracDB.CreateSilence(ctx, Silence{
					ResourceKind: model.KindMonitor,
					ResourceID:   "api",
					CreatedAt:    tc.createdAt,
					Until:        tc.until,
				}); err == nil {
					t.Errorf("CreateSilence(createdAt=%s, until=%s) succeeded, want error", tc.createdAt, tc.until)
				}
			})
		}
		if got := countRows(t, fracDB, "silences"); got != 0 {
			t.Errorf("silences rows after rejected creates = %d, want 0", got)
		}
	})
}

// TestHasOpenIncident verifies HasOpenIncident returns false when absent, true
// while open, false after resolved, and surfaces an error on a closed database.
func TestHasOpenIncident(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	if has, err := db.HasOpenIncident(ctx, model.KindMonitor, "api"); err != nil || has {
		t.Fatalf("HasOpenIncident(absent) = (%v, %v), want (false, nil)", has, err)
	}

	mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		OpenedAt:     t0,
	}, nil)

	if has, err := db.HasOpenIncident(ctx, model.KindMonitor, "api"); err != nil || !has {
		t.Fatalf("HasOpenIncident(open) = (%v, %v), want (true, nil)", has, err)
	}
	plan := explainQueryPlan(t, db, hasOpenIncidentQuery, string(model.KindMonitor), "api")
	if !strings.Contains(strings.Join(plan, "\n"), "incidents_open_uq") {
		t.Errorf("HasOpenIncident query plan = %v, want incidents_open_uq", plan)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if has, err := db.HasOpenIncident(canceledCtx, model.KindMonitor, "api"); !errors.Is(err, context.Canceled) {
		t.Errorf("HasOpenIncident(canceled ctx) = (%v, %v), want context.Canceled", has, err)
	}
	if has, err := db.HasOpenIncident(ctx, model.KindGroup, "api"); err != nil || has {
		t.Errorf("HasOpenIncident(other kind) = (%v, %v), want (false, nil)", has, err)
	}
	if has, err := db.HasOpenIncident(ctx, model.KindMonitor, "web"); err != nil || has {
		t.Errorf("HasOpenIncident(other id) = (%v, %v), want (false, nil)", has, err)
	}

	if _, err := db.ResolveIncident(ctx, model.KindMonitor, "api", t0.Add(time.Minute), nil); err != nil {
		t.Fatalf("ResolveIncident: %v", err)
	}
	if has, err := db.HasOpenIncident(ctx, model.KindMonitor, "api"); err != nil || has {
		t.Fatalf("HasOpenIncident(resolved) = (%v, %v), want (false, nil)", has, err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if has, err := db.HasOpenIncident(ctx, model.KindMonitor, "api"); err == nil {
		t.Errorf("HasOpenIncident(closed db) = (%v, nil), want error", has)
	}
}
