package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// openV5Database opens path with only migrations up to version 5 visible,
// simulating a database written by the release that predates the notification
// attempt events.
func openV5Database(t *testing.T, path string) *DB {
	t.Helper()
	saved := schemaMigrations
	var upToV5 []migration
	for _, m := range saved {
		if m.version <= 5 {
			upToV5 = append(upToV5, m)
		}
	}
	schemaMigrations = upToV5
	defer func() { schemaMigrations = saved }()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open v5 database: %v", err)
	}
	return db
}

// openV6Database opens path with only migrations up to version 6 visible,
// simulating a database written by the release that introduced the attempt
// ledger but predates the seed that backfills it.
func openV6Database(t *testing.T, path string) *DB {
	t.Helper()
	saved := schemaMigrations
	var upToV6 []migration
	for _, m := range saved {
		if m.version <= 6 {
			upToV6 = append(upToV6, m)
		}
	}
	schemaMigrations = upToV6
	defer func() { schemaMigrations = saved }()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open v6 database: %v", err)
	}
	return db
}

// TestMigrationV6AddsNotificationAttempts pins migration 6: it creates the
// attempt-event table and its window index, and it applies to a database an
// earlier release left at v5.
func TestMigrationV6AddsNotificationAttempts(t *testing.T) {
	ctx := context.Background()

	fresh := openTempDB(t)
	versions := appliedVersions(t, fresh)
	if !slices.Equal(versions, allMigrationVersions()) {
		t.Fatalf("schema_migrations versions = %v, want %v", versions, allMigrationVersions())
	}
	wantCols := []string{"id", "destination", "result_class", "at"}
	if cols := columns(t, fresh, "notification_attempts"); !slices.Equal(cols, wantCols) {
		t.Fatalf("notification_attempts columns = %v, want %v", cols, wantCols)
	}
	if indexes := schemaNames(t, fresh, "index"); !indexes["notification_attempts_window_idx"] {
		t.Errorf("notification_attempts_window_idx missing (have %v)", keys(indexes))
	}

	// The upgrade path: v5 has no table, reopening moves the database forward.
	path := filepath.Join(t.TempDir(), "risu.db")
	v5 := openV5Database(t, path)
	if v, err := v5.SchemaVersion(ctx); err != nil || v != 5 {
		t.Fatalf("v5 SchemaVersion = %d (%v), want 5", v, err)
	}
	if tables := schemaNames(t, v5, "table"); tables["notification_attempts"] {
		t.Fatalf("v5 database already has notification_attempts")
	}
	if err := v5.Close(); err != nil {
		t.Fatalf("close v5 database: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("reopen v5 database: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	if v, err := upgraded.SchemaVersion(ctx); err != nil || v != schemaMigrations[len(schemaMigrations)-1].version {
		t.Fatalf("upgraded SchemaVersion = %d (%v), want %d", v, err, schemaMigrations[len(schemaMigrations)-1].version)
	}
	if cols := columns(t, upgraded, "notification_attempts"); !slices.Equal(cols, wantCols) {
		t.Errorf("upgraded notification_attempts columns = %v, want %v", cols, wantCols)
	}
	if indexes := schemaNames(t, upgraded, "index"); !indexes["notification_attempts_window_idx"] {
		t.Errorf("upgraded database is missing notification_attempts_window_idx")
	}
}

// TestMigrationV8SeedsAttemptLedger covers the upgrade gap: a v5 database has
// successful deliveries but no attempt events, so an active rate-limit window
// would start empty after the upgrade. Migration 8 backfills one event per
// delivered job from delivered_at; a job that never delivered seeds nothing.
func TestMigrationV8SeedsAttemptLedger(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")
	t1 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	v5 := openV5Database(t, path)
	inc := mustOpenIncident(t, v5, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t1,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: t1, ResultClass: model.ResultConfigError},
		{Destination: "hooks", Event: "opened", CreatedAt: t1, ResultClass: model.ResultUnreachable},
		{Destination: "script", Event: "opened", CreatedAt: t1, ResultClass: model.ResultConfigError},
	})
	jobs := jobsForIncident(t, v5, inc)

	// One delivered job (seeded), one failed job (not seeded), and one job
	// recorded delivered without a delivery timestamp (not seedable).
	if err := v5.FinishJob(ctx, jobs[0].ID, JobOutcome{State: JobDelivered, Attempts: 1, DeliveredAt: t1}); err != nil {
		t.Fatalf("FinishJob(delivered): %v", err)
	}
	if err := v5.FinishJob(ctx, jobs[1].ID, JobOutcome{State: JobFailed, Attempts: 1}); err != nil {
		t.Fatalf("FinishJob(failed): %v", err)
	}
	if err := v5.FinishJob(ctx, jobs[2].ID, JobOutcome{State: JobDelivered, Attempts: 1}); err != nil {
		t.Fatalf("FinishJob(delivered without timestamp): %v", err)
	}
	if err := v5.Close(); err != nil {
		t.Fatalf("close v5 database: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })

	if v, err := upgraded.SchemaVersion(ctx); err != nil || v != schemaMigrations[len(schemaMigrations)-1].version {
		t.Fatalf("upgraded SchemaVersion = %d (%v), want %d", v, err, schemaMigrations[len(schemaMigrations)-1].version)
	}

	rows, err := upgraded.ReadDB().QueryContext(ctx,
		`SELECT destination, result_class, at FROM notification_attempts ORDER BY id`)
	if err != nil {
		t.Fatalf("read seeded attempts: %v", err)
	}
	defer rows.Close()
	var seeded []string
	for rows.Next() {
		var dest, class, at string
		if err := rows.Scan(&dest, &class, &at); err != nil {
			t.Fatalf("scan seeded attempt: %v", err)
		}
		seeded = append(seeded, dest+"|"+class+"|"+at)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate seeded attempts: %v", err)
	}
	want := []string{"hooks|config_error|" + FormatTime(t1)}
	if !slices.Equal(seeded, want) {
		t.Fatalf("seeded attempts = %v, want %v", seeded, want)
	}

	// The seed ran once: reopening an up-to-date database adds nothing.
	if err := upgraded.Close(); err != nil {
		t.Fatalf("close upgraded database: %v", err)
	}
	again, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer again.Close()
	if n := countRows(t, again, "notification_attempts"); n != 1 {
		t.Errorf("attempts after reopen = %d, want 1 (migration 8 must not reseed)", n)
	}
}

// attemptFingerprints returns the ledger rows as destination|class|at, in id
// order.
func attemptFingerprints(t *testing.T, db *DB) []string {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT destination, result_class, at FROM notification_attempts ORDER BY id`)
	if err != nil {
		t.Fatalf("read attempts: %v", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var destination, class, at string
		if err := rows.Scan(&destination, &class, &at); err != nil {
			t.Fatalf("scan attempt: %v", err)
		}
		out = append(out, destination+"|"+class+"|"+at)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate attempts: %v", err)
	}
	return out
}

// TestMigrationV8SeedsPerDestinationAndClass: the charge match includes the
// destination/class pair, so a charge for one pair must not suppress
// backfilling another. It must also share the delivery's timestamp (below).
func TestMigrationV8SeedsPerDestinationAndClass(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	v6 := openV6Database(t, path)
	inc := mustOpenIncident(t, v6, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{
		{Destination: "a", Event: "opened", CreatedAt: t0, ResultClass: model.ResultUnreachable},
		{Destination: "b", Event: "opened", CreatedAt: t0, ResultClass: model.ResultUnreachable},
	})
	jobs := jobsForIncident(t, v6, inc)

	// v6-era charging: B's attempt shares B's delivery second, so B is already
	// counted and must not seed again. A has no charge at its timestamp, so it
	// still needs the seed.
	if err := v6.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO notification_attempts (destination, result_class, at)
			 VALUES ('b', ?, ?)`,
			string(model.ResultUnreachable), FormatTime(t0))
		return err
	}); err != nil {
		t.Fatalf("charge destination b: %v", err)
	}
	for _, j := range jobs {
		if err := v6.FinishJob(ctx, j.ID, JobOutcome{
			State: JobDelivered, Attempts: 1, DeliveredAt: t0,
		}); err != nil {
			t.Fatalf("FinishJob(delivered): %v", err)
		}
	}
	if err := v6.Close(); err != nil {
		t.Fatalf("close v6 database: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })

	got := attemptFingerprints(t, upgraded)
	want := []string{
		"b|unreachable|" + FormatTime(t0), // the existing charge
		"a|unreachable|" + FormatTime(t0), // only A is backfilled
	}
	if !slices.Equal(got, want) {
		t.Fatalf("attempts after upgrade = %v, want %v (the seed is per destination/class)", got, want)
	}
}

// TestMigrationV8SeedsPastADistinctChargeSecond is the reported case: nine v5
// deliveries plus one v6 charge at a different second. The charge is evidence
// for its own delivery, not for the whole pair, so all nine must seed and the
// ledger rebuilds the ten units the window had consumed.
func TestMigrationV8SeedsPastADistinctChargeSecond(t *testing.T) {
	const deliveries = 9
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	chargeAt := t0.Add(time.Minute)

	v5 := openV5Database(t, path)
	jobs := make([]NotificationJob, deliveries)
	for i := range jobs {
		jobs[i] = NotificationJob{
			Destination: "hooks", Event: "opened", CreatedAt: t0, ResultClass: model.ResultUnreachable,
		}
	}
	inc := mustOpenIncident(t, v5, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, jobs)
	for _, j := range jobsForIncident(t, v5, inc) {
		if err := v5.FinishJob(ctx, j.ID, JobOutcome{
			State: JobDelivered, Attempts: 1, DeliveredAt: t0,
		}); err != nil {
			t.Fatalf("FinishJob(delivered): %v", err)
		}
	}
	if err := v5.Close(); err != nil {
		t.Fatalf("close v5 database: %v", err)
	}

	// The v6 writer charged one attempt for the pair at a distinct second.
	v6 := openV6Database(t, path)
	chargeAttempt(t, v6, "hooks", string(model.ResultUnreachable), chargeAt)
	if err := v6.Close(); err != nil {
		t.Fatalf("close v6 database: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })

	want := []string{"hooks|unreachable|" + FormatTime(chargeAt)}
	for i := 0; i < deliveries; i++ {
		want = append(want, "hooks|unreachable|"+FormatTime(t0))
	}
	if got := attemptFingerprints(t, upgraded); !slices.Equal(got, want) {
		t.Fatalf("attempts after upgrade = %v, want %v (the charge must not suppress other seconds)", got, want)
	}
}

// TestMigrationV8SkipsOnlyTheChargedSecond: a v6 charge proves only its own
// second was recorded, so a delivery at a different second still seeds. The
// pair-level rule skipped both; the timestamp-level rule skips one.
func TestMigrationV8SkipsOnlyTheChargedSecond(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	v6 := openV6Database(t, path)
	inc := mustOpenIncident(t, v6, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: t0, ResultClass: model.ResultUnreachable},
		{Destination: "hooks", Event: "opened", CreatedAt: t1, ResultClass: model.ResultUnreachable},
	})
	jobs := jobsForIncident(t, v6, inc)
	for i, at := range []time.Time{t0, t1} {
		if err := v6.FinishJob(ctx, jobs[i].ID, JobOutcome{
			State: JobDelivered, Attempts: 1, DeliveredAt: at,
		}); err != nil {
			t.Fatalf("FinishJob(delivered): %v", err)
		}
	}
	chargeAttempt(t, v6, "hooks", string(model.ResultUnreachable), t0)
	if err := v6.Close(); err != nil {
		t.Fatalf("close v6 database: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })

	want := []string{
		"hooks|unreachable|" + FormatTime(t0), // the existing charge
		"hooks|unreachable|" + FormatTime(t1), // the delivery at another second
	}
	if got := attemptFingerprints(t, upgraded); !slices.Equal(got, want) {
		t.Fatalf("attempts after upgrade = %v, want %v (only the charged second is skipped)", got, want)
	}
}

// v8Charge is one delivered job or one pre-existing ledger row in a migration-8
// fixture.
type v8Charge struct {
	destination string
	class       model.ResultClass
	at          time.Time
}

// upgradeV8 seeds a v6 database with the delivered jobs and charges, runs the
// upgrade, and returns the ledger fingerprints sorted so the assertion does not
// depend on insert order. It also reopens the upgraded database and requires the
// ledger unchanged: migration 8 must never reseed.
func upgradeV8(t *testing.T, delivered, charged []v8Charge) []string {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")

	v6 := openV6Database(t, path)
	if len(delivered) > 0 {
		jobs := make([]NotificationJob, len(delivered))
		openAt := delivered[0].at
		for i, d := range delivered {
			jobs[i] = NotificationJob{
				Destination: d.destination, Event: "opened", CreatedAt: d.at, ResultClass: d.class,
			}
			if d.at.Before(openAt) {
				openAt = d.at
			}
		}
		inc := mustOpenIncident(t, v6, Incident{
			ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: openAt,
		}, jobs)
		for i, j := range jobsForIncident(t, v6, inc) {
			if err := v6.FinishJob(ctx, j.ID, JobOutcome{
				State: JobDelivered, Attempts: 1, DeliveredAt: delivered[i].at,
			}); err != nil {
				t.Fatalf("FinishJob(delivered %d): %v", i, err)
			}
		}
	}
	for _, c := range charged {
		chargeAttempt(t, v6, c.destination, string(c.class), c.at)
	}
	if err := v6.Close(); err != nil {
		t.Fatalf("close v6 database: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	got := attemptFingerprints(t, upgraded)
	slices.Sort(got)
	if err := upgraded.Close(); err != nil {
		t.Fatalf("close upgraded database: %v", err)
	}

	again, err := Open(path)
	if err != nil {
		t.Fatalf("reopen upgraded database: %v", err)
	}
	t.Cleanup(func() { _ = again.Close() })
	reseeded := attemptFingerprints(t, again)
	slices.Sort(reseeded)
	if !slices.Equal(reseeded, got) {
		t.Fatalf("attempts after reopen = %v, want the post-seed ledger %v (migration 8 must not reseed)", reseeded, got)
	}
	return got
}

// TestMigrationV8SeedsTheSameSecondDifference is the reported case: two
// delivered jobs and one charge in the same (destination, class, second) are two
// attempts, so the migration must keep the one delivery the charge cannot
// explain. Seeding zero for the whole second under-counts the window.
func TestMigrationV8SeedsTheSameSecondDifference(t *testing.T) {
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	delivered := []v8Charge{
		{destination: "hooks", class: model.ResultUnreachable, at: t0},
		{destination: "hooks", class: model.ResultUnreachable, at: t0},
	}
	charged := []v8Charge{{destination: "hooks", class: model.ResultUnreachable, at: t0}}

	got := upgradeV8(t, delivered, charged)
	want := []string{
		"hooks|unreachable|" + FormatTime(t0),
		"hooks|unreachable|" + FormatTime(t0),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("attempts after upgrade = %v, want %v (one charge + the one uncharged delivery)", got, want)
	}
}

// TestMigrationV8SameSecondCounts covers the arithmetic the seed applies per
// (destination, class, second): the positive difference between the delivered
// rows and the ledger rows already there. A second with at least as many charges
// as deliveries seeds nothing; an empty second is untouched.
func TestMigrationV8SameSecondCounts(t *testing.T) {
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	row := func(at time.Time) v8Charge {
		return v8Charge{destination: "hooks", class: model.ResultUnreachable, at: at}
	}
	fp := func(at time.Time) string { return "hooks|unreachable|" + FormatTime(at) }

	cases := []struct {
		name      string
		delivered []v8Charge
		charged   []v8Charge
		want      []string
	}{
		{
			name:      "three delivered no charge",
			delivered: []v8Charge{row(t0), row(t0), row(t0)},
			want:      []string{fp(t0), fp(t0), fp(t0)},
		},
		{
			name:      "two delivered two charges",
			delivered: []v8Charge{row(t0), row(t0)},
			charged:   []v8Charge{row(t0), row(t0)},
			want:      []string{fp(t0), fp(t0)},
		},
		{
			name: "nothing delivered nothing charged",
			want: nil,
		},
		{
			name:      "distinct seconds are counted apart",
			delivered: []v8Charge{row(t0), row(t0), row(t1)},
			charged:   []v8Charge{row(t0)},
			want:      []string{fp(t0), fp(t0), fp(t1)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := upgradeV8(t, tc.delivered, tc.charged)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("attempts after upgrade = %v, want %v", got, tc.want)
			}
		})
	}
}

// chargeAttempt inserts one event as the v6 writer did, so an upgrade test can
// model a charge that predates migration 8.
func chargeAttempt(t *testing.T, db *DB, destination, class string, at time.Time) {
	t.Helper()
	if err := db.write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO notification_attempts (destination, result_class, at) VALUES (?, ?, ?)`,
			destination, class, FormatTime(at))
		return err
	}); err != nil {
		t.Fatalf("charge %s/%s: %v", destination, class, err)
	}
}

// TestMigrationV8SeedsWhenLedgerIsEmpty: v6 ran but never sent an attempt, so
// every delivered row predates the ledger and all of them seed. Their timestamps
// are deliberately on both sides of v6's applied_at: an empty ledger is the
// provenance proof, not wall-clock order. A reopen does not reseed.
func TestMigrationV8SeedsWhenLedgerIsEmpty(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")

	v6 := openV6Database(t, path)
	appliedAt, err := ParseTime(appliedAtByVersion(t, v6.ReadDB())[6])
	if err != nil {
		t.Fatalf("parse v6 applied_at: %v", err)
	}
	before := appliedAt.Add(-time.Hour)
	after := appliedAt.Add(time.Hour)

	inc := mustOpenIncident(t, v6, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: before,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: before, ResultClass: model.ResultConfigError},
		{Destination: "hooks", Event: "opened", CreatedAt: after, ResultClass: model.ResultConfigError},
	})
	jobs := jobsForIncident(t, v6, inc)
	for i, at := range []time.Time{before, after} {
		if err := v6.FinishJob(ctx, jobs[i].ID, JobOutcome{
			State: JobDelivered, Attempts: 1, DeliveredAt: at,
		}); err != nil {
			t.Fatalf("FinishJob(delivered): %v", err)
		}
	}
	if err := v6.Close(); err != nil {
		t.Fatalf("close v6 database: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	want := []string{
		"hooks|config_error|" + FormatTime(before),
		"hooks|config_error|" + FormatTime(after),
	}
	if got := attemptFingerprints(t, upgraded); !slices.Equal(got, want) {
		t.Fatalf("attempts after upgrade = %v, want %v (an empty ledger seeds every delivery)", got, want)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatalf("close upgraded database: %v", err)
	}

	// The seed runs once: reopening an up-to-date database adds nothing.
	again, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = again.Close() })
	if n := countRows(t, again, "notification_attempts"); n != len(want) {
		t.Errorf("attempts after reopen = %d, want %d (migration 8 must not reseed)", n, len(want))
	}
}

// TestMigrationV9IndexesAttemptAge pins the prune index: retention deletes
// attempts by at alone, which the (destination, result_class, at) window index
// cannot seek.
func TestMigrationV9IndexesAttemptAge(t *testing.T) {
	ctx := context.Background()
	db := openTempDB(t)

	if v, err := db.SchemaVersion(ctx); err != nil || v != schemaMigrations[len(schemaMigrations)-1].version {
		t.Fatalf("SchemaVersion = %d (%v), want %d", v, err, schemaMigrations[len(schemaMigrations)-1].version)
	}
	if indexes := schemaNames(t, db, "index"); !indexes["notification_attempts_at_idx"] {
		t.Fatalf("notification_attempts_at_idx missing (have %v)", keys(indexes))
	}

	plan := queryPlan(t, db,
		`SELECT id FROM notification_attempts WHERE at < ?`,
		FormatTime(retentionBase))
	if !strings.Contains(plan, "notification_attempts_at_idx") {
		t.Errorf("prune SELECT does not use notification_attempts_at_idx:\n%s", plan)
	}
}

// queryPlan renders EXPLAIN QUERY PLAN for one statement.
func queryPlan(t *testing.T, db *DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", query, err)
	}
	defer rows.Close()

	var details []string
	for rows.Next() {
		var (
			id, parent, notUsed int
			detail              string
		)
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate query plan: %v", err)
	}
	return strings.Join(details, "\n")
}

// TestReserveAttempt covers the pre-egress reservation: one immutable event per
// call, routed from the job row (never from the caller), and FinishJob adds
// nothing of its own.
func TestReserveAttempt(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t0.Add(2 * time.Minute)
	t3 := t0.Add(3 * time.Minute)
	clk := clock.NewFake(t0)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clk)

	inc := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: t0, ResultClass: model.ResultConfigError},
		{Destination: "hooks", Event: "opened", CreatedAt: t0, ResultClass: model.ResultUnreachable},
		{Destination: "script", Event: "opened", CreatedAt: t0},
	})
	jobs := jobsForIncident(t, db, inc)

	clk.SetWall(t1)
	charged, sendDeadline, err := db.ReserveAttempt(ctx, jobs[0].ID, 0, 0, time.Minute, 0)
	if err != nil || !charged {
		t.Fatalf("ReserveAttempt = (%v, %v), want charged", charged, err)
	}
	// The store computes the deadline inside the transaction, from the clock it
	// read there, and returns it for the caller's gate and provider bound.
	if want := t1.Add(time.Minute); !sendDeadline.Equal(want) {
		t.Errorf("sendDeadline = %s, want the charge instant + timeout %s", sendDeadline, want)
	}
	if got, err := db.AttemptsSince(ctx, "hooks", model.ResultConfigError, t0); err != nil || got != 1 {
		t.Fatalf("AttemptsSince after one reservation = %d (%v), want 1", got, err)
	}
	// The reservation advances the job's own max_attempts counter in the same
	// transaction, so a lost outcome write cannot leave it queued at the old
	// count and let a later tick exceed the budget. It does not deliver it. The
	// fallback deadline is also set, so a lost outcome cannot resend immediately:
	// the send could still be running for its cleanup tail after the deadline.
	j := readJob(t, db, jobs[0].ID)
	if j.State != JobQueued || j.Attempts != 1 {
		t.Errorf("job after reservation = state %q attempts %d, want queued/1", j.State, j.Attempts)
	}
	if want := sendDeadline.Add(cleanupAllowance); !j.NextAttemptAt.Equal(want) {
		t.Errorf("fallback next_attempt_at = %s, want sendDeadline + cleanupAllowance %s", j.NextAttemptAt, want)
	}

	// Every call is one attempt, even for the same job, and it carries the clock
	// read inside the writer transaction.
	clk.SetWall(t2)
	charged, _, err = db.ReserveAttempt(ctx, jobs[0].ID, 0, 0, 0, 0)
	if err != nil || !charged {
		t.Fatalf("ReserveAttempt(second) = (%v, %v), want charged", charged, err)
	}
	if got, err := db.AttemptsSince(ctx, "hooks", model.ResultConfigError, t0); err != nil || got != 2 {
		t.Errorf("AttemptsSince after two reservations = %d (%v), want 2", got, err)
	}
	if got := readJob(t, db, jobs[0].ID).Attempts; got != 2 {
		t.Errorf("job attempts after two reservations = %d, want 2", got)
	}
	if got, err := db.AttemptsSince(ctx, "hooks", model.ResultConfigError, t2); err != nil || got != 1 {
		t.Errorf("AttemptsSince(since t2) = %d (%v), want 1", got, err)
	}

	// The event's routing comes from the job row: another destination/class and
	// an empty class are attributed exactly as the job was written.
	clk.SetWall(t3)
	if _, _, err := db.ReserveAttempt(ctx, jobs[1].ID, 0, 0, 0, 0); err != nil {
		t.Fatalf("ReserveAttempt(unreachable job): %v", err)
	}
	if got, err := db.AttemptsSince(ctx, "hooks", model.ResultUnreachable, t0); err != nil || got != 1 {
		t.Errorf("AttemptsSince(hooks, unreachable) = %d (%v), want 1", got, err)
	}
	if _, _, err := db.ReserveAttempt(ctx, jobs[2].ID, 0, 0, 0, 0); err != nil {
		t.Fatalf("ReserveAttempt(empty class job): %v", err)
	}
	if got, err := db.AttemptsSince(ctx, "script", "", t0); err != nil || got != 1 {
		t.Errorf("AttemptsSince(script, empty class) = %d (%v), want 1", got, err)
	}

	// FinishJob records the outcome only: it must not insert an attempt.
	if err := db.FinishJob(ctx, jobs[0].ID, JobOutcome{
		State: JobDelivered, Attempts: 2, DeliveredAt: t2,
	}); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}
	if got, err := db.AttemptsSince(ctx, "hooks", model.ResultConfigError, t0); err != nil || got != 2 {
		t.Errorf("AttemptsSince after FinishJob = %d (%v), want 2 (no double insert)", got, err)
	}

	// A reservation for a job that does not exist is an error, not a silently
	// dropped charge, and it changes nothing: no event row, no attempt count.
	beforeAttempts := readJob(t, db, jobs[0].ID).Attempts
	if _, _, err := db.ReserveAttempt(ctx, 999_999, 0, 0, 0, 0); err == nil {
		t.Error("ReserveAttempt accepted a missing job")
	}
	if got := readJob(t, db, jobs[0].ID).Attempts; got != beforeAttempts {
		t.Errorf("job attempts after a failed reservation = %d, want %d", got, beforeAttempts)
	}
	if got, err := db.AttemptsSince(ctx, "hooks", model.ResultConfigError, t0); err != nil || got != 2 {
		t.Errorf("AttemptsSince after a missing-job reservation = %d (%v), want 2", got, err)
	}
}

// TestReserveAttemptBudgetBoundary pins the atomic budget: the count and the
// charge share one transaction, and the charge that would exceed the limit
// writes nothing.
func TestReserveAttemptBudgetBoundary(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	const window = time.Hour
	const limit = 2
	clk := clock.NewFake(t0)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clk)

	inc := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: t0, ResultClass: model.ResultConfigError},
	})
	jobID := jobsForIncident(t, db, inc)[0].ID

	for i := 1; i <= limit; i++ {
		charged, _, err := db.ReserveAttempt(ctx, jobID, window, limit, 0, time.Second)
		if err != nil || !charged {
			t.Fatalf("charge %d = (%v, %v), want charged", i, charged, err)
		}
	}
	before := readJob(t, db, jobID)

	charged, _, err := db.ReserveAttempt(ctx, jobID, window, limit, 0, time.Second)
	if err != nil {
		t.Fatalf("over-budget charge: %v", err)
	}
	if charged {
		t.Fatalf("over-budget charge = true, want false at the limit %d", limit)
	}
	if n := countRows(t, db, "notification_attempts"); n != limit {
		t.Errorf("attempts after a refused charge = %d, want %d", n, limit)
	}
	after := readJob(t, db, jobID)
	if after.Attempts != before.Attempts || !after.NextAttemptAt.Equal(before.NextAttemptAt) {
		t.Errorf("refused charge changed the job: attempts %d->%d next %s->%s",
			before.Attempts, after.Attempts, before.NextAttemptAt, after.NextAttemptAt)
	}

	// Once the window has fully passed, the budget reopens.
	clk.SetWall(t0.Add(window + time.Second))
	charged, _, err = db.ReserveAttempt(ctx, jobID, window, limit, 0, time.Second)
	if err != nil || !charged {
		t.Fatalf("charge after the window = (%v, %v), want charged", charged, err)
	}
	if n := countRows(t, db, "notification_attempts"); n != limit+1 {
		t.Errorf("attempts after the window = %d, want %d", n, limit+1)
	}
}

// TestReserveAttemptBudgetCountStopsAtLimit pins the bounded budget count: the
// query reads at most `limit` matching rows, not the whole window, even when the
// ledger is far larger.
func TestReserveAttemptBudgetCountStopsAtLimit(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	const seeded = 50
	const limit = 7
	clk := clock.NewFake(base)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clk)

	inc := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: base,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: base, ResultClass: model.ResultConfigError},
	})
	jobID := jobsForIncident(t, db, inc)[0].ID
	seedAttempts(t, db, seeded, base)

	visited := -1
	saved := testBudgetCountRows
	testBudgetCountRows = func(n int) { visited = n }
	t.Cleanup(func() { testBudgetCountRows = saved })

	charged, _, err := db.ReserveAttempt(ctx, jobID, time.Hour, limit, 0, time.Second)
	if err != nil {
		t.Fatalf("ReserveAttempt: %v", err)
	}
	if charged {
		t.Fatalf("charge = true, want false with %d attempts in the window", seeded)
	}
	if visited != limit {
		t.Errorf("budget count visited %d rows, want %d (the LIMIT bound)", visited, limit)
	}
	if n := countRows(t, db, "notification_attempts"); n != seeded {
		t.Errorf("attempts after a refused charge = %d, want %d", n, seeded)
	}
}

// TestReserveAttemptBudgetLargeLedger pins the boundary behaviour with a ledger
// much larger than the limit: 0 disables the budget, 1 and N refuse, N+1 charges.
func TestReserveAttemptBudgetLargeLedger(t *testing.T) {
	const seeded = 55
	cases := []struct {
		name       string
		limit      int
		want       bool
		wantLedger int
	}{
		{"disabled", 0, true, seeded + 1},
		{"one", 1, false, seeded},
		{"equal to the ledger", seeded, false, seeded},
		{"above the ledger", seeded + 1, true, seeded + 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
			clk := clock.NewFake(base)
			db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clk)

			inc := mustOpenIncident(t, db, Incident{
				ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: base,
			}, []NotificationJob{
				{Destination: "hooks", Event: "opened", CreatedAt: base, ResultClass: model.ResultConfigError},
			})
			jobID := jobsForIncident(t, db, inc)[0].ID
			seedAttempts(t, db, seeded, base)

			charged, _, err := db.ReserveAttempt(ctx, jobID, time.Hour, c.limit, 0, time.Second)
			if err != nil {
				t.Fatalf("ReserveAttempt(limit=%d): %v", c.limit, err)
			}
			if charged != c.want {
				t.Errorf("charge with limit %d over %d attempts = %v, want %v", c.limit, seeded, charged, c.want)
			}
			if n := countRows(t, db, "notification_attempts"); n != c.wantLedger {
				t.Errorf("attempts with limit %d = %d, want %d", c.limit, n, c.wantLedger)
			}
		})
	}
}

// TestReserveAttemptIgnoresFutureCharges: the budget window is bounded at both
// ends. A clock rollback can leave a charge timestamped after the current
// reading; that row is not evidence of a send inside the window and must not
// suppress alerts until the clock catches up.
func TestReserveAttemptIgnoresFutureCharges(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	future := base.Add(time.Hour)
	clk := clock.NewFake(base)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clk)

	inc := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: base,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: base, ResultClass: model.ResultUnreachable},
	})
	jobID := jobsForIncident(t, db, inc)[0].ID

	// Store a charge after the current reading, as a clock rollback leaves one.
	clk.SetWall(future)
	charged, _, err := db.ReserveAttempt(ctx, jobID, 0, 0, 0, 0)
	if err != nil || !charged {
		t.Fatalf("seed future charge = (%v, %v), want charged", charged, err)
	}
	clk.SetWall(base)

	// The future charge is outside [base-1m, base] and must not spend the budget.
	charged, _, err = db.ReserveAttempt(ctx, jobID, time.Minute, 1, 0, 0)
	if err != nil {
		t.Fatalf("charge at base: %v", err)
	}
	if !charged {
		t.Fatalf("charge at base = false, want true: the attempt at %s is in the future, not inside the window", future)
	}

	// Once the clock reaches that attempt it is inside the window and the budget
	// is spent.
	clk.SetWall(future)
	charged, _, err = db.ReserveAttempt(ctx, jobID, time.Minute, 1, 0, 0)
	if err != nil {
		t.Fatalf("charge at the future attempt: %v", err)
	}
	if charged {
		t.Fatalf("charge at %s = true, want false: the stored attempt is now inside the window", future)
	}
}

// TestReserveAttemptDeadlineStartsAfterTheWriterWait is the writer-contention
// regression: the send deadline is computed inside the transaction, so a
// reservation that queued behind the single writer for longer than the send
// timeout still returns a fresh one. A deadline taken before queueing would
// already have elapsed by the time the charge committed.
func TestReserveAttemptDeadlineStartsAfterTheWriterWait(t *testing.T) {
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	const shift = 7 * time.Second
	const sendBudget = 2 * time.Second
	const retryDelay = 1500 * time.Millisecond
	clk := clock.NewFake(base)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clk)

	inc := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: base,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: base, ResultClass: model.ResultConfigError},
	})
	jobID := jobsForIncident(t, db, inc)[0].ID

	// Hold the single writer inside a transaction.
	entered := make(chan struct{})
	release := make(chan struct{})
	held := make(chan struct{})
	go func() {
		defer close(held)
		_ = db.write(context.Background(), func(context.Context, *sql.Tx) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	type result struct {
		charged  bool
		deadline time.Time
		err      error
	}
	done := make(chan result, 1)
	go func() {
		charged, deadline, err := db.ReserveAttempt(context.Background(), jobID, time.Hour, 10, sendBudget, retryDelay)
		done <- result{charged: charged, deadline: deadline, err: err}
	}()

	// The wait alone (7s) is longer than the whole send budget (2s).
	clk.Advance(shift)
	close(release)
	<-held
	got := <-done
	if got.err != nil || !got.charged {
		t.Fatalf("ReserveAttempt = (%v, %v), want charged", got.charged, got.err)
	}

	// The charge carries the post-wait clock, not a pre-queue reading.
	wantAt := FormatTime(base.Add(shift))
	rows := attemptFingerprints(t, db)
	if len(rows) != 1 || rows[0] != "hooks|config_error|"+wantAt {
		t.Errorf("attempts = %v, want one at the post-wait clock %q", rows, wantAt)
	}
	// The deadline starts there too, so the writer wait did not consume it.
	wantDeadline := base.Add(shift).Add(sendBudget)
	if !got.deadline.Equal(wantDeadline) {
		t.Errorf("sendDeadline = %s, want the post-wait charge instant + budget %s", got.deadline, wantDeadline)
	}
	if got.deadline.Before(base.Add(sendBudget)) {
		t.Errorf("sendDeadline = %s, want it after the pre-wait deadline %s", got.deadline, base.Add(sendBudget))
	}
	wantNext := FormatTimeCeil(wantDeadline.Add(cleanupAllowance).Add(retryDelay))
	if got := FormatTime(readJob(t, db, jobID).NextAttemptAt); got != wantNext {
		t.Errorf("fallback next_attempt_at = %q, want %q", got, wantNext)
	}
}

// TestReserveAttemptFallbackIsDeadlinePlusCleanupPlusDelay pins the fallback's
// build-up: the send deadline the store computed at the charge, the cleanup
// allowance the provider may still be inside after it (a script's WaitDelay
// tail), and the retry delay. It is the safety net for a lost outcome write
// only.
func TestReserveAttemptFallbackIsDeadlinePlusCleanupPlusDelay(t *testing.T) {
	base := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	const sendBudget = 2 * time.Second
	const retryDelay = 500 * time.Millisecond
	clk := clock.NewFake(base)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clk)

	inc := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: base,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: base, ResultClass: model.ResultConfigError},
	})
	jobID := jobsForIncident(t, db, inc)[0].ID

	charged, sendDeadline, err := db.ReserveAttempt(context.Background(), jobID, 0, 0, sendBudget, retryDelay)
	if err != nil || !charged {
		t.Fatalf("ReserveAttempt = (%v, %v), want charged", charged, err)
	}
	wantDeadline := base.Add(sendBudget)
	if !sendDeadline.Equal(wantDeadline) {
		t.Errorf("sendDeadline = %s, want %s (charge instant + budget)", sendDeadline, wantDeadline)
	}

	// Fallback = ceil(deadline + cleanup allowance + retry delay).
	want := FormatTimeCeil(sendDeadline.Add(cleanupAllowance).Add(retryDelay))
	if got := FormatTime(readJob(t, db, jobID).NextAttemptAt); got != want {
		t.Errorf("fallback next_attempt_at = %q, want %q (deadline + cleanup + retry delay)", got, want)
	}
	// The allowance is real: a fallback without it would be due earlier.
	if early := FormatTimeCeil(sendDeadline.Add(retryDelay)); early == want {
		t.Errorf("fallback %q carries no cleanup allowance", want)
	}

	// A zero timeout is a zero send allowance: the deadline is the charge
	// instant, and the fallback still carries the cleanup allowance and delay.
	clk.Advance(time.Minute)
	at := base.Add(time.Minute)
	charged, sendDeadline, err = db.ReserveAttempt(context.Background(), jobID, 0, 0, 0, retryDelay)
	if err != nil || !charged {
		t.Fatalf("ReserveAttempt(zero timeout) = (%v, %v), want charged", charged, err)
	}
	if !sendDeadline.Equal(at) {
		t.Errorf("sendDeadline with a zero timeout = %s, want the charge instant %s", sendDeadline, at)
	}
	want = FormatTimeCeil(at.Add(cleanupAllowance).Add(retryDelay))
	if got := FormatTime(readJob(t, db, jobID).NextAttemptAt); got != want {
		t.Errorf("fallback next_attempt_at = %q, want %q", got, want)
	}
}

// TestFinishJobRoundsFutureDeadlineUp pins the direction of the two formatters:
// next_attempt_at is a future instant, so it must never be stored earlier than
// requested; delivered_at is a recorded past instant and keeps truncating down.
func TestFinishJobRoundsFutureDeadlineUp(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	delay := 90*time.Second + 250*time.Millisecond

	inc := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{{Destination: "hooks", Event: "opened", CreatedAt: t0}})
	jobID := jobsForIncident(t, db, inc)[0].ID

	if err := db.FinishJob(ctx, jobID, JobOutcome{
		State:         JobQueued,
		At:            t0.Add(1500 * time.Millisecond),
		NextAttemptAt: t0.Add(delay),
		Attempts:      1,
	}); err != nil {
		t.Fatalf("FinishJob(queued): %v", err)
	}
	j := readJob(t, db, jobID)
	want := t0.Add(91 * time.Second) // 90.25s rounded up
	if !j.NextAttemptAt.Equal(want) {
		t.Errorf("next_attempt_at = %s, want %s (rounded up)", j.NextAttemptAt, want)
	}
	if j.NextAttemptAt.Before(t0.Add(delay)) {
		t.Errorf("next_attempt_at = %s, earlier than the requested deadline %s", j.NextAttemptAt, t0.Add(delay))
	}

	// A recorded delivery time keeps the downward truncation.
	if err := db.FinishJob(ctx, jobID, JobOutcome{
		State:       JobDelivered,
		At:          t0.Add(1500 * time.Millisecond),
		DeliveredAt: t0.Add(1500 * time.Millisecond),
		Attempts:    1,
	}); err != nil {
		t.Fatalf("FinishJob(delivered): %v", err)
	}
	if got := readJob(t, db, jobID).DeliveredAt; !got.Equal(t0.Add(time.Second)) {
		t.Errorf("delivered_at = %s, want %s (truncated down)", got, t0.Add(time.Second))
	}
}

// TestAttemptsSinceCountsEveryAttempt is the regression for per-job counting:
// three real attempts of the SAME job are three budget units, not one. The
// rows are immutable events, so nothing a later outcome writes can erase them.
func TestAttemptsSinceCountsEveryAttempt(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t0.Add(2 * time.Minute)
	t3 := t0.Add(3 * time.Minute)
	clk := clock.NewFake(t0)
	db := openClockDBAt(t, filepath.Join(t.TempDir(), "risu.db"), clk)

	inc := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: t0,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: t0, ResultClass: model.ResultConfigError},
	})
	jobID := jobsForIncident(t, db, inc)[0].ID

	// One job, three real attempts, one reservation each.
	for _, at := range []time.Time{t1, t2, t3} {
		clk.SetWall(at)
		if _, _, err := db.ReserveAttempt(ctx, jobID, 0, 0, 0, 0); err != nil {
			t.Fatalf("ReserveAttempt(%s): %v", at, err)
		}
	}

	cases := []struct {
		dest  string
		class model.ResultClass
		since time.Time
		want  int
	}{
		{"hooks", model.ResultConfigError, t0, 3},
		{"hooks", model.ResultConfigError, t1, 3}, // every attempt is at or after t1
		{"hooks", model.ResultConfigError, t3, 1}, // only the last attempt
		{"hooks", model.ResultConfigError, t3.Add(time.Second), 0},
		{"hooks", model.ResultUnreachable, t0, 0},  // another class
		{"script", model.ResultConfigError, t0, 0}, // another destination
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

	// A suppressed outcome records no attempt of its own: it must neither add a
	// row nor disturb the three already recorded.
	if err := db.FinishJob(ctx, jobID, JobOutcome{State: JobCoalesced, Attempts: 3}); err != nil {
		t.Fatalf("FinishJob(coalesced): %v", err)
	}
	if got, err := db.AttemptsSince(ctx, "hooks", model.ResultConfigError, t0); err != nil || got != 3 {
		t.Errorf("AttemptsSince after a suppressed outcome = %d (%v), want 3", got, err)
	}
}

// TestAttemptsSinceFilters covers the matrix the rate limit relies on: one row
// per attempt, filtered by destination, result_class and window. An empty
// result_class is stored as ” and matched the same way.
func TestAttemptsSinceFilters(t *testing.T) {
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
		{Destination: "hooks", Event: "opened", CreatedAt: t0},
	})
	inc2 := mustOpenIncident(t, db, Incident{
		ResourceKind: model.KindMonitor, ResourceID: "web", OpenedAt: t1,
	}, []NotificationJob{
		{Destination: "hooks", Event: "opened", CreatedAt: t1, ResultClass: model.ResultConfigError},
	})

	jobs1 := jobsForIncident(t, db, inc1)
	jobs2 := jobsForIncident(t, db, inc2)

	// One reservation per job, at the time the test later reads back.
	for jobID, at := range map[int64]time.Time{
		jobs1[0].ID: t1,
		jobs1[1].ID: t2,
		jobs1[2].ID: t3,
		jobs1[3].ID: t1,
		jobs2[0].ID: t4,
	} {
		clk.SetWall(at)
		if _, _, err := db.ReserveAttempt(ctx, jobID, 0, 0, 0, 0); err != nil {
			t.Fatalf("ReserveAttempt(%d): %v", jobID, err)
		}
	}
	// The delivered rows feed coalescing, which still reads delivered_at only.
	for jobID, at := range map[int64]time.Time{
		jobs1[0].ID: t1,
		jobs1[2].ID: t3,
		jobs1[3].ID: t1,
	} {
		if err := db.FinishJob(ctx, jobID, JobOutcome{State: JobDelivered, Attempts: 1, DeliveredAt: at}); err != nil {
			t.Fatalf("FinishJob(%d): %v", jobID, err)
		}
	}
	if err := db.FinishJob(ctx, jobs2[0].ID, JobOutcome{State: JobFailed, Attempts: 1}); err != nil {
		t.Fatalf("FinishJob(failed): %v", err)
	}

	cases := []struct {
		dest  string
		class model.ResultClass
		since time.Time
		want  int
	}{
		{"hooks", model.ResultConfigError, t0, 2},  // delivered t1 + failed t4
		{"hooks", model.ResultConfigError, t4, 1},  // only t4
		{"hooks", model.ResultConfigError, t1, 2},  // both timestamps are at or after t1
		{"hooks", model.ResultUnreachable, t0, 1},  // the retry-scheduled attempt
		{"hooks", "", t0, 1},                       // empty class normalised to ''
		{"script", model.ResultConfigError, t0, 1}, // a different destination
		{"hooks", model.ResultTimeout, t0, 0},      // a different class
		{"nobody", model.ResultConfigError, t0, 0}, // a different destination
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

	// Coalescing still reads delivered_at only: a failed attempt is not a
	// delivery, so it must not satisfy the window key.
	if last, ok, err := db.LastDelivery(ctx, DeliveryKey{Destination: "hooks", IncidentID: inc1, Event: "opened"}); err != nil || !ok || !last.Equal(t1) {
		t.Errorf("LastDelivery(hooks,%d,opened) = (%s, %v, %v), want (%s, true, nil)", inc1, last, ok, err, t1)
	}
	if last, ok, err := db.LastDelivery(ctx, DeliveryKey{Destination: "hooks", IncidentID: inc2, Event: "opened"}); err != nil || ok || !last.IsZero() {
		t.Errorf("LastDelivery(hooks,%d,opened) = (%s, %v, %v), want zero/false/nil (a failure is not a delivery)", inc2, last, ok, err)
	}
}
