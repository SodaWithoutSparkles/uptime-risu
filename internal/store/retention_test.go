package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// retentionBase is the cutoff every retention test prunes at. Timestamps below
// it are expired, timestamps above it are fresh; no clock is consulted by Prune
// (D23), so the boundary is exactly the policy the test passes.
var retentionBase = time.Date(2026, 10, 20, 6, 0, 0, 0, time.UTC)

const (
	// seedExpired is more than two prune chunks: a single chunk cannot delete
	// it all, so the looping and the rerun-after-cancel behaviour are exercised
	// for real.
	seedExpired = 2500
	// seedFresh rows sit just after the cutoff and must survive every prune.
	seedFresh = 100
)

// expiredAt returns the i-th expired timestamp: all of them strictly before
// retentionBase.
func expiredAt(i int) time.Time {
	return retentionBase.Add(-time.Duration(seedExpired-i) * time.Second)
}

// freshAt returns the i-th fresh timestamp: all of them strictly after
// retentionBase.
func freshAt(i int) time.Time {
	return retentionBase.Add(time.Duration(i+1) * time.Second)
}

// retentionPolicy prunes every table at retentionBase.
func retentionPolicy() PrunePolicy {
	return PrunePolicy{
		ResultsBefore:     retentionBase,
		IntervalsBefore:   retentionBase,
		RollupsBefore:     retentionBase,
		TransitionsBefore: retentionBase,
		IncidentsBefore:   retentionBase,
	}
}

// carryRetentionPolicy is the zero policy: every table is kept, forever.
var carryRetentionPolicy = PrunePolicy{}

// seedRetention fills every prunable table with seedExpired expired rows and
// seedFresh fresh ones, plus the rows that retention must never touch:
// an open interval, an open incident (with its queued job) and a job that
// belongs to no incident.
func seedRetention(t *testing.T, db *DB) {
	t.Helper()
	ctx := context.Background()

	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		prepare := func(query string) (*sql.Stmt, error) { return tx.PrepareContext(ctx, query) }

		// results: one row per check.
		rs, err := prepare(`INSERT INTO results (monitor_id, at, latency_ms, result_class, ok)
		                    VALUES ('api', ?, 10, 'ok', 1)`)
		if err != nil {
			return err
		}
		defer rs.Close()
		for i := 0; i < seedExpired; i++ {
			if _, err := rs.ExecContext(ctx, FormatTime(expiredAt(i))); err != nil {
				return err
			}
		}
		for i := 0; i < seedFresh; i++ {
			if _, err := rs.ExecContext(ctx, FormatTime(freshAt(i))); err != nil {
				return err
			}
		}

		// state_intervals: closed history plus one open interval whose start is
		// long expired. The open row is current state, not history.
		is, err := prepare(`INSERT INTO state_intervals
		                    (resource_kind, resource_id, state, start_at, end_at, config_generation)
		                    VALUES ('monitor', 'api', ?, ?, ?, 1)`)
		if err != nil {
			return err
		}
		defer is.Close()
		for i := 0; i < seedExpired; i++ {
			end := expiredAt(i)
			state := "UP"
			if i%2 == 1 {
				state = "DOWN"
			}
			if _, err := is.ExecContext(ctx, state,
				FormatTime(end.Add(-time.Minute)), FormatTime(end)); err != nil {
				return err
			}
		}
		for i := 0; i < seedFresh; i++ {
			end := freshAt(i)
			if _, err := is.ExecContext(ctx, "UP",
				FormatTime(end.Add(-time.Minute)), FormatTime(end)); err != nil {
				return err
			}
		}
		if _, err := is.ExecContext(ctx, "UP",
			FormatTime(retentionBase.Add(-24*time.Hour)), nil); err != nil {
			return err
		}

		// rollups: warm history keyed by bucket.
		us, err := prepare(`INSERT INTO rollups
		                    (resource_id, resource_kind, bucket_start, bucket_seconds,
		                     up_seconds, down_seconds, unknown_seconds, max_gap_seconds, observations)
		                    VALUES ('api', 'monitor', ?, 3600, 0, 0, 0, 0, 0)`)
		if err != nil {
			return err
		}
		defer us.Close()
		for i := 0; i < seedExpired; i++ {
			if _, err := us.ExecContext(ctx, FormatTime(expiredAt(i))); err != nil {
				return err
			}
		}
		for i := 0; i < seedFresh; i++ {
			if _, err := us.ExecContext(ctx, FormatTime(freshAt(i))); err != nil {
				return err
			}
		}

		// transitions: the durable log.
		ts, err := prepare(`INSERT INTO transitions
		                    (resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
		                    VALUES ('monitor', 'api', NULL, 'UP', ?, 0, 'check')`)
		if err != nil {
			return err
		}
		defer ts.Close()
		for i := 0; i < seedExpired; i++ {
			if _, err := ts.ExecContext(ctx, FormatTime(expiredAt(i))); err != nil {
				return err
			}
		}
		for i := 0; i < seedFresh; i++ {
			if _, err := ts.ExecContext(ctx, FormatTime(freshAt(i))); err != nil {
				return err
			}
		}

		// incidents and their jobs. Every resolved incident has one job; the
		// open incident has one; one extra job belongs to no incident at all.
		inc, err := prepare(`INSERT INTO incidents (resource_kind, resource_id, opened_at, resolved_at)
		                     VALUES ('monitor', ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer inc.Close()
		job, err := prepare(`INSERT INTO notification_jobs (incident_id, destination, state, created_at)
		                     VALUES (?, 'hook', 'delivered', ?)`)
		if err != nil {
			return err
		}
		defer job.Close()

		addIncident := func(resourceID string, openedAt, resolvedAt time.Time) error {
			res, err := inc.ExecContext(ctx, resourceID, FormatTime(openedAt), FormatTime(resolvedAt))
			if err != nil {
				return err
			}
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			_, err = job.ExecContext(ctx, id, FormatTime(openedAt))
			return err
		}
		for i := 0; i < seedExpired; i++ {
			end := expiredAt(i)
			if err := addIncident(fmt.Sprintf("m-%d", i), end.Add(-5*time.Minute), end); err != nil {
				return err
			}
		}
		for i := 0; i < seedFresh; i++ {
			end := freshAt(i)
			if err := addIncident(fmt.Sprintf("fresh-%d", i), end.Add(-5*time.Minute), end); err != nil {
				return err
			}
		}

		// The open incident: opened long ago, never resolved, so retention
		// leaves it and its job alone.
		res, err := inc.ExecContext(ctx, "open-mon", FormatTime(retentionBase.Add(-48*time.Hour)), nil)
		if err != nil {
			return err
		}
		openID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := job.ExecContext(ctx, openID, FormatTime(retentionBase.Add(-48*time.Hour))); err != nil {
			return err
		}

		// A job that is not attached to an incident must never be swept up by
		// incident retention.
		if _, err := job.ExecContext(ctx, nil, FormatTime(retentionBase)); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed retention fixtures: %v", err)
	}
}

// scalarCount runs a single-value count query on the read pool.
func scalarCount(t *testing.T, db *DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func TestPruneKeepsLatestAcceptedTimeOnly(t *testing.T) {
	db := openTempDB(t)
	ctx := t.Context()
	apply(t, db, model.KindMonitor, "api", "", model.StateUp, expiredAt(0), 1)
	for _, r := range []CheckResult{
		{MonitorID: "api", At: expiredAt(2), Class: model.ResultTimeout, Err: "timeout", LatencyMS: 1000},
		{MonitorID: "api", At: expiredAt(1), Class: model.ResultOK, OK: true},
		{MonitorID: "api", At: expiredAt(3), Class: model.ResultOK, OK: true, Disposition: ResultSuperseded},
	} {
		if err := db.RecordCheck(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Prune(ctx, PrunePolicy{ResultsBefore: retentionBase}); err != nil {
		t.Fatal(err)
	}
	got := snapshot(t, db)[0]
	if !got.LastCheckAt.Equal(expiredAt(2)) || got.ResultClass != "" || got.Error != "" || got.LatencyMS != 0 {
		t.Fatalf("after pruning, want only the last accepted check time: %+v", got)
	}
}

// TestPruneDeletesChunkedExpiredRows is the core retention contract (§8.4,
// D-RET): every table loses exactly its expired rows in 1000-row transactions,
// the fresh rows, the open interval and the open incident survive, a rerun
// reports nothing, and a zero policy touches nothing at all.
func TestPruneDeletesChunkedExpiredRows(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	seedRetention(t, db)

	// A zero policy means "keep forever" for every table.
	rep, err := db.Prune(ctx, carryRetentionPolicy)
	if err != nil {
		t.Fatalf("Prune(zero policy): %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("Prune(zero policy) = %+v, want an empty report", rep)
	}
	if n := countRows(t, db, "results"); n != seedExpired+seedFresh {
		t.Errorf("results rows after zero-policy prune = %d, want %d", n, seedExpired+seedFresh)
	}

	rep, err = db.Prune(ctx, retentionPolicy())
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	want := PruneReport{
		Results:     seedExpired,
		Intervals:   seedExpired,
		Rollups:     seedExpired,
		Transitions: seedExpired - 1, // one per-resource anchor survives
		Incidents:   seedExpired,
		Jobs:        seedExpired,
	}
	if rep != want {
		t.Errorf("Prune report = %+v, want %+v", rep, want)
	}

	// Exactly the fresh rows remain, plus the single transition anchor that
	// keeps the opening state of the retained window discoverable.
	// The open interval and the open incident are current state, and the
	// unattached job belongs to no incident.
	for _, tc := range []struct {
		table string
		want  int
	}{
		{"results", seedFresh},
		{"state_intervals", seedFresh + 1},
		{"rollups", seedFresh},
		{"transitions", seedFresh + 1},
		{"incidents", seedFresh + 1},
		{"notification_jobs", seedFresh + 1 + 1},
	} {
		if n := countRows(t, db, tc.table); n != tc.want {
			t.Errorf("%s rows = %d, want %d", tc.table, n, tc.want)
		}
	}

	// Nothing expired is left in any table, except the one transition anchor.
	for _, tc := range []struct {
		what  string
		query string
		want  int
	}{
		{"results", `SELECT count(*) FROM results WHERE at < ?`, 0},
		{"closed intervals", `SELECT count(*) FROM state_intervals WHERE end_at IS NOT NULL AND end_at < ?`, 0},
		{"rollups", `SELECT count(*) FROM rollups WHERE bucket_start < ?`, 0},
		{"transitions", `SELECT count(*) FROM transitions WHERE at < ?`, 1},
		{"resolved incidents", `SELECT count(*) FROM incidents WHERE resolved_at IS NOT NULL AND resolved_at < ?`, 0},
	} {
		if n := scalarCount(t, db, tc.query, FormatTime(retentionBase)); n != tc.want {
			t.Errorf("%d expired %s rows survived retention, want %d", n, tc.what, tc.want)
		}
	}

	// The open interval is intact, with its original start.
	if n := scalarCount(t, db,
		`SELECT count(*) FROM state_intervals
		  WHERE resource_kind = 'monitor' AND resource_id = 'api'
		    AND end_at IS NULL AND start_at = ?`,
		FormatTime(retentionBase.Add(-24*time.Hour))); n != 1 {
		t.Errorf("open interval rows = %d, want the one seeded row intact", n)
	}

	// The open incident and its queued job are intact; the unattached job is
	// still there.
	if n := scalarCount(t, db,
		`SELECT count(*) FROM incidents WHERE resource_id = 'open-mon' AND resolved_at IS NULL`); n != 1 {
		t.Errorf("open incident rows = %d, want 1", n)
	}
	if n := scalarCount(t, db,
		`SELECT count(*) FROM notification_jobs j JOIN incidents i ON i.id = j.incident_id
		  WHERE i.resource_id = 'open-mon'`); n != 1 {
		t.Errorf("open incident jobs = %d, want 1", n)
	}
	if n := scalarCount(t, db,
		`SELECT count(*) FROM notification_jobs WHERE incident_id IS NULL`); n != 1 {
		t.Errorf("unattached jobs = %d, want 1", n)
	}

	// A rerun finds nothing to delete and reports zeros.
	rep, err = db.Prune(ctx, retentionPolicy())
	if err != nil {
		t.Fatalf("second Prune: %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("second Prune report = %+v, want an empty report", rep)
	}
	if n := countRows(t, db, "results"); n != seedFresh {
		t.Errorf("results rows after rerun = %d, want %d", n, seedFresh)
	}
}

// TestPruneCanceledMidRunConverges proves the interruptibility contract (§8.4):
// a cancelled prune stops between chunks, the committed chunks stay committed,
// nothing is half-deleted, and a later full run reaches exactly the same state
// as an uninterrupted prune.
//
// Cancellation is injected through the writer's after-commit test seam, so it
// lands deterministically after the second results chunk rather than racing the
// scheduler.
func TestPruneCanceledMidRunConverges(t *testing.T) {
	db := openTempDB(t)
	seedRetention(t, db)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var commits int
	db.testAfterCommit = func() {
		commits++
		if commits == 2 {
			cancel()
		}
	}
	rep, err := db.Prune(ctx, retentionPolicy())
	db.testAfterCommit = nil

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Prune after cancel = %v, want context.Canceled", err)
	}

	// Two chunks committed before the cancellation was observed: the report
	// describes exactly them, and no other table was touched.
	if want := (PruneReport{Results: 2 * pruneChunkSize}); rep != want {
		t.Errorf("partial report = %+v, want %+v", rep, want)
	}
	if n := scalarCount(t, db, `SELECT count(*) FROM results WHERE at < ?`, FormatTime(retentionBase)); n != seedExpired-2*pruneChunkSize {
		t.Errorf("expired results left after cancel = %d, want %d", n, seedExpired-2*pruneChunkSize)
	}
	if n := countRows(t, db, "state_intervals"); n != seedExpired+seedFresh+1 {
		t.Errorf("state_intervals rows after cancel = %d, want the untouched seed", n)
	}
	if n := countRows(t, db, "transitions"); n != seedExpired+seedFresh {
		t.Errorf("transitions rows after cancel = %d, want the untouched seed", n)
	}
	if n := countRows(t, db, "incidents"); n != seedExpired+seedFresh+1 {
		t.Errorf("incidents rows after cancel = %d, want the untouched seed", n)
	}

	// The database is consistent: every committed chunk was a whole number of
	// rows, and a fresh run converges on the same state an uninterrupted prune
	// would have produced.
	full := retentionPolicy()
	rep, err = db.Prune(context.Background(), full)
	if err != nil {
		t.Fatalf("Prune after cancel: %v", err)
	}
	want := PruneReport{
		Results:     seedExpired - 2*pruneChunkSize,
		Intervals:   seedExpired,
		Rollups:     seedExpired,
		Transitions: seedExpired - 1, // one per-resource anchor survives
		Incidents:   seedExpired,
		Jobs:        seedExpired,
	}
	if rep != want {
		t.Errorf("converging report = %+v, want %+v", rep, want)
	}
	if n := countRows(t, db, "results"); n != seedFresh {
		t.Errorf("results rows after converge = %d, want %d", n, seedFresh)
	}
	if n := scalarCount(t, db, `SELECT count(*) FROM state_intervals WHERE end_at IS NULL`); n != 1 {
		t.Errorf("open intervals after converge = %d, want 1", n)
	}
	if n := countRows(t, db, "transitions"); n != seedFresh+1 {
		t.Errorf("transitions rows after converge = %d, want %d", n, seedFresh+1)
	}

	rep, err = db.Prune(context.Background(), full)
	if err != nil {
		t.Fatalf("Prune on converged database: %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("Prune on converged database = %+v, want an empty report", rep)
	}
}

// TestPruneCanceledBeforeStart checks the simplest cancellation contract: a
// context that is already done deletes nothing and reports no progress.
func TestPruneCanceledBeforeStart(t *testing.T) {
	db := openTempDB(t)
	seedRetention(t, db)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rep, err := db.Prune(ctx, retentionPolicy())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Prune with cancelled context = %v, want context.Canceled", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("report = %+v, want empty", rep)
	}
	if n := countRows(t, db, "results"); n != seedExpired+seedFresh {
		t.Errorf("results rows = %d, want %d", n, seedExpired+seedFresh)
	}
}

// seedSilences inserts expired, recent and active silences. "Expired" rows have
// until_at strictly before retentionBase and are the only rows a silence prune
// at that cutoff may delete. "Recent" rows have until_at after the cutoff, so
// they are not far enough in the past yet. The active silence ends well in the
// future and must survive every policy.
func seedSilences(t *testing.T, db *DB, expired, recent int) {
	t.Helper()
	ctx := context.Background()

	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO silences
			(resource_kind, resource_id, created_at, until_at, reason)
			VALUES ('monitor', ?, ?, ?, NULL)`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for i := 0; i < expired; i++ {
			until := expiredAt(i)
			if _, err := stmt.ExecContext(ctx, fmt.Sprintf("expired-%d", i),
				FormatTime(until.Add(-time.Hour)), FormatTime(until)); err != nil {
				return err
			}
		}
		for i := 0; i < recent; i++ {
			until := freshAt(i)
			if _, err := stmt.ExecContext(ctx, fmt.Sprintf("recent-%d", i),
				FormatTime(until.Add(-time.Hour)), FormatTime(until)); err != nil {
				return err
			}
		}

		_, err = stmt.ExecContext(ctx, "active",
			FormatTime(retentionBase.Add(-time.Hour)),
			FormatTime(retentionBase.Add(72*time.Hour)))
		return err
	})
	if err != nil {
		t.Fatalf("seed silence fixtures: %v", err)
	}
}

// TestPruneSilences is the silence retention contract: a zero policy deletes
// nothing, a cutoff deletes exactly the silences that ended before it, recent
// and active silences survive, and a rerun reports nothing.
func TestPruneSilences(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	seedSilences(t, db, seedExpired, seedFresh)

	rep, err := db.Prune(ctx, carryRetentionPolicy)
	if err != nil {
		t.Fatalf("Prune(zero policy): %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("Prune(zero policy) = %+v, want an empty report", rep)
	}
	if n := countRows(t, db, "silences"); n != seedExpired+seedFresh+1 {
		t.Errorf("silences rows after zero-policy prune = %d, want %d", n, seedExpired+seedFresh+1)
	}

	rep, err = db.Prune(ctx, PrunePolicy{SilencesBefore: retentionBase})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if want := (PruneReport{Silences: seedExpired}); rep != want {
		t.Errorf("Prune report = %+v, want %+v", rep, want)
	}
	if n := countRows(t, db, "silences"); n != seedFresh+1 {
		t.Errorf("silences rows after prune = %d, want %d", n, seedFresh+1)
	}
	if n := scalarCount(t, db,
		`SELECT count(*) FROM silences WHERE until_at < ?`, FormatTime(retentionBase)); n != 0 {
		t.Errorf("expired silences left after prune = %d, want 0", n)
	}
	if n := scalarCount(t, db,
		`SELECT count(*) FROM silences WHERE resource_id = 'active' AND until_at > ?`,
		FormatTime(retentionBase)); n != 1 {
		t.Errorf("active silences after prune = %d, want 1", n)
	}

	rep, err = db.Prune(ctx, PrunePolicy{SilencesBefore: retentionBase})
	if err != nil {
		t.Fatalf("second Prune: %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("second Prune report = %+v, want an empty report", rep)
	}
}

// TestPruneSilencesCanceledMidRunConverges proves the same interruptibility
// contract for silences: a cancelled prune stops between chunks with only the
// committed chunks reported, and a rerun converges on the uninterrupted state.
func TestPruneSilencesCanceledMidRunConverges(t *testing.T) {
	db := openTempDB(t)
	expired := 2*pruneChunkSize + 100
	seedSilences(t, db, expired, seedFresh)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var commits int
	db.testAfterCommit = func() {
		commits++
		if commits == 1 {
			cancel()
		}
	}
	rep, err := db.Prune(ctx, PrunePolicy{SilencesBefore: retentionBase})
	db.testAfterCommit = nil

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Prune after cancel = %v, want context.Canceled", err)
	}
	if want := (PruneReport{Silences: pruneChunkSize}); rep != want {
		t.Errorf("partial report = %+v, want %+v", rep, want)
	}
	if n := scalarCount(t, db,
		`SELECT count(*) FROM silences WHERE until_at < ?`, FormatTime(retentionBase)); n != expired-pruneChunkSize {
		t.Errorf("expired silences left after cancel = %d, want %d", n, expired-pruneChunkSize)
	}

	rep, err = db.Prune(context.Background(), PrunePolicy{SilencesBefore: retentionBase})
	if err != nil {
		t.Fatalf("Prune after cancel: %v", err)
	}
	if want := (PruneReport{Silences: int64(expired - pruneChunkSize)}); rep != want {
		t.Errorf("converging report = %+v, want %+v", rep, want)
	}
	if n := countRows(t, db, "silences"); n != seedFresh+1 {
		t.Errorf("silences rows after converge = %d, want %d", n, seedFresh+1)
	}

	rep, err = db.Prune(context.Background(), PrunePolicy{SilencesBefore: retentionBase})
	if err != nil {
		t.Fatalf("Prune on converged database: %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("Prune on converged database = %+v, want an empty report", rep)
	}
}

// TestPruneTransitionsKeepsAnchors is the §8.2 contract for the durable log:
// pruning must leave every resource's newest transition older than the cutoff
// in place, because that row is the opening state a history query from the
// cutoff reconstructs from. Fresh transitions survive too, a rerun with the
// same cutoff deletes nothing, and a resource whose only transition is old
// keeps it.
func TestPruneTransitionsKeepsAnchors(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	type resourceWant struct {
		anchorID int64
		anchorTo model.State
		fresh    int
	}
	wants := map[string]*resourceWant{
		"a": {anchorTo: model.StateDown, fresh: 2},
		"b": {anchorTo: model.StateUp, fresh: 2},
		"c": {anchorTo: model.StateDown},
	}

	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO transitions
			(resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
			VALUES ('monitor', ?, NULL, ?, ?, 0, 'check')`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		insert := func(resourceID string, to model.State, at time.Time) (int64, error) {
			res, err := stmt.ExecContext(ctx, resourceID, string(to), FormatTime(at))
			if err != nil {
				return 0, err
			}
			return res.LastInsertId()
		}
		old := func(resourceID string, to model.State, before time.Duration) (int64, error) {
			return insert(resourceID, to, retentionBase.Add(-before))
		}
		fresh := func(resourceID string, to model.State, after time.Duration) (int64, error) {
			return insert(resourceID, to, retentionBase.Add(after))
		}

		// Three old transitions per resource; the last old row inserted is the
		// anchor because it is also the greatest (at, id) below the cutoff.
		if _, err := old("a", model.StateDown, 3*time.Hour); err != nil {
			return err
		}
		if _, err := old("a", model.StateUp, 2*time.Hour); err != nil {
			return err
		}
		if wants["a"].anchorID, err = old("a", wants["a"].anchorTo, time.Hour); err != nil {
			return err
		}
		if _, err := fresh("a", model.StateUp, time.Hour); err != nil {
			return err
		}
		if _, err := fresh("a", model.StateDown, 2*time.Hour); err != nil {
			return err
		}

		if _, err := old("b", model.StateUp, 4*time.Hour); err != nil {
			return err
		}
		if _, err := old("b", model.StateDown, 2*time.Hour); err != nil {
			return err
		}
		if wants["b"].anchorID, err = old("b", wants["b"].anchorTo, 30*time.Minute); err != nil {
			return err
		}
		if _, err := fresh("b", model.StateDown, time.Hour); err != nil {
			return err
		}
		if _, err := fresh("b", model.StateUp, 3*time.Hour); err != nil {
			return err
		}

		// c has nothing but one old transition: its anchor is its only row.
		wants["c"].anchorID, err = old("c", wants["c"].anchorTo, 5*time.Hour)
		return err
	})
	if err != nil {
		t.Fatalf("seed transitions: %v", err)
	}

	policy := PrunePolicy{TransitionsBefore: retentionBase}
	rep, err := db.Prune(ctx, policy)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if want := int64(4); rep.Transitions != want {
		t.Errorf("Prune deleted %d transitions, want %d (7 old rows minus 3 anchors)", rep.Transitions, want)
	}

	// Three anchors plus four fresh rows.
	if n := countRows(t, db, "transitions"); n != 7 {
		t.Errorf("transitions rows = %d, want 7", n)
	}

	for id, want := range wants {
		if n := scalarCount(t, db,
			`SELECT count(*) FROM transitions WHERE resource_kind = 'monitor' AND resource_id = ?`,
			id); n != 1+want.fresh {
			t.Errorf("%s rows = %d, want %d (anchor + fresh)", id, n, 1+want.fresh)
		}
		if n := scalarCount(t, db,
			`SELECT count(*) FROM transitions
			  WHERE resource_kind = 'monitor' AND resource_id = ? AND at < ?`,
			id, FormatTime(retentionBase)); n != 1 {
			t.Errorf("%s old rows = %d, want only the anchor", id, n)
		}

		anchor, err := db.LastTransitionBefore(ctx, model.KindMonitor, id, retentionBase)
		if err != nil {
			t.Fatalf("LastTransitionBefore(%s, cutoff): %v", id, err)
		}
		if anchor == nil {
			t.Fatalf("LastTransitionBefore(%s, cutoff) = nil, want the anchor", id)
		}
		if anchor.ID != want.anchorID || anchor.ToState != want.anchorTo {
			t.Errorf("LastTransitionBefore(%s, cutoff) = {id:%d to:%s}, want {id:%d to:%s}",
				id, anchor.ID, anchor.ToState, want.anchorID, want.anchorTo)
		}

		fresh, err := db.TransitionsBetween(ctx, model.KindMonitor, id,
			retentionBase, retentionBase.Add(4*time.Hour), 10)
		if err != nil {
			t.Fatalf("TransitionsBetween(%s, cutoff): %v", id, err)
		}
		if len(fresh) != want.fresh {
			t.Errorf("TransitionsBetween(%s, cutoff) returned %d rows, want %d", id, len(fresh), want.fresh)
		}
	}

	// A second prune with the same cutoff finds no non-anchor old rows.
	rep, err = db.Prune(ctx, policy)
	if err != nil {
		t.Fatalf("second Prune: %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("second Prune report = %+v, want an empty report", rep)
	}
	if n := countRows(t, db, "transitions"); n != 7 {
		t.Errorf("transitions rows after rerun = %d, want 7", n)
	}
}

// TestPruneTransitionsAnchorMatchesHistoryOrdering covers the clock-step case:
// the per-resource anchor must be the row history actually reads as the window's
// predecessor — greatest (at, id) below the cutoff — not the greatest id.
//
// A clock step can write an older timestamp after a newer one, so the highest id
// among expired rows is not necessarily the newest row. If the anchor used
// MAX(id), pruning would delete the row LastTransitionBefore returns and keep one
// it never looks at, leaving the retained window's opening state wrong.
func TestPruneTransitionsAnchorMatchesHistoryOrdering(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO transitions
			(resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
			VALUES ('monitor', ?, NULL, ?, ?, 0, 'check')`)
		if err != nil {
			return err
		}
		defer stmt.Close()

		insert := func(resourceID string, to model.State, at time.Time) error {
			_, err := stmt.ExecContext(ctx, resourceID, string(to), FormatTime(at))
			return err
		}

		// clock-step: inserted newest-first, so the higher id carries the older
		// timestamp — exactly what a backwards clock step produces. MAX(id)
		// keeps DOWN at -6h; the (at,id) ordering history uses keeps UP at -2h.
		if err := insert("clock-step", model.StateUp, retentionBase.Add(-2*time.Hour)); err != nil {
			return err
		}
		if err := insert("clock-step", model.StateDown, retentionBase.Add(-6*time.Hour)); err != nil {
			return err
		}
		if err := insert("clock-step", model.StateUp, retentionBase.Add(time.Hour)); err != nil {
			return err
		}

		// id-order: insert order agrees with time order, so both orderings pick
		// the same anchor. It guards against over-correcting the selection.
		if err := insert("id-order", model.StateUp, retentionBase.Add(-6*time.Hour)); err != nil {
			return err
		}
		if err := insert("id-order", model.StateDown, retentionBase.Add(-2*time.Hour)); err != nil {
			return err
		}

		// same-at: identical timestamps are broken by id, the same tie-break
		// LastTransitionBefore applies.
		if err := insert("same-at", model.StateUp, retentionBase.Add(-3*time.Hour)); err != nil {
			return err
		}
		return insert("same-at", model.StateDown, retentionBase.Add(-3*time.Hour))
	})
	if err != nil {
		t.Fatalf("seed transitions: %v", err)
	}

	cutoff := retentionBase
	resources := []string{"clock-step", "id-order", "same-at"}

	// The fixture only proves anything while MAX(id) and (at,id) disagree for
	// clock-step; assert that, rather than trusting the insertion order.
	var byID, byAt int64
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT id FROM transitions
		  WHERE resource_kind = 'monitor' AND resource_id = 'clock-step' AND at < ?
		  ORDER BY id DESC LIMIT 1`, FormatTime(cutoff)).Scan(&byID); err != nil {
		t.Fatalf("select max id: %v", err)
	}
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT id FROM transitions
		  WHERE resource_kind = 'monitor' AND resource_id = 'clock-step' AND at < ?
		  ORDER BY at DESC, id DESC LIMIT 1`, FormatTime(cutoff)).Scan(&byAt); err != nil {
		t.Fatalf("select newest by at: %v", err)
	}
	if byID == byAt {
		t.Fatalf("fixture does not separate MAX(id)=%d from newest-by-(at,id)=%d", byID, byAt)
	}

	// What history returns before pruning is the state the window opens in; the
	// anchor must be exactly that row.
	expected := make(map[string]model.Transition, len(resources))
	for _, id := range resources {
		row, err := db.LastTransitionBefore(ctx, model.KindMonitor, id, cutoff)
		if err != nil {
			t.Fatalf("LastTransitionBefore(%s): %v", id, err)
		}
		if row == nil {
			t.Fatalf("LastTransitionBefore(%s) = nil, want a seeded row", id)
		}
		expected[id] = *row
	}
	if got := expected["clock-step"].ID; got != byAt {
		t.Fatalf("history anchor for clock-step = %d, want the newest-by-(at,id) row %d", got, byAt)
	}

	policy := PrunePolicy{TransitionsBefore: cutoff}
	rep, err := db.Prune(ctx, policy)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	// Two old rows per resource minus one anchor each.
	if want := int64(3); rep.Transitions != want {
		t.Errorf("Prune deleted %d transitions, want %d", rep.Transitions, want)
	}

	for _, id := range resources {
		want := expected[id]

		if n := scalarCount(t, db,
			`SELECT count(*) FROM transitions
			  WHERE resource_kind = 'monitor' AND resource_id = ? AND at < ?`,
			id, FormatTime(cutoff)); n != 1 {
			t.Errorf("%s old rows = %d, want only the anchor", id, n)
		}
		if n := scalarCount(t, db,
			`SELECT count(*) FROM transitions WHERE id = ?`, want.ID); n != 1 {
			t.Errorf("%s anchor id %d was pruned, want it preserved", id, want.ID)
		}

		// The preserved row is the one the reader still returns, so the retained
		// window opens in the same state it did before pruning.
		got, err := db.LastTransitionBefore(ctx, model.KindMonitor, id, cutoff)
		if err != nil {
			t.Fatalf("LastTransitionBefore(%s) after prune: %v", id, err)
		}
		if got == nil {
			t.Fatalf("LastTransitionBefore(%s) after prune = nil, want %d", id, want.ID)
		}
		if got.ID != want.ID || got.ToState != want.ToState {
			t.Errorf("LastTransitionBefore(%s) after prune = {id:%d to:%s}, want {id:%d to:%s}",
				id, got.ID, got.ToState, want.ID, want.ToState)
		}
	}

	// clock-step keeps UP at -2h, not DOWN at -6h.
	if anchor := expected["clock-step"]; anchor.ToState != model.StateUp {
		t.Errorf("clock-step anchor state = %s, want UP", anchor.ToState)
	}

	// Fresh rows are untouched and a rerun deletes nothing.
	if n := countRows(t, db, "transitions"); n != 4 {
		t.Errorf("transitions rows = %d, want 3 anchors + 1 fresh", n)
	}
	rep, err = db.Prune(ctx, policy)
	if err != nil {
		t.Fatalf("second Prune: %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("second Prune report = %+v, want an empty report", rep)
	}
}

// TestPruneTransitionsNoOldRows checks the trivial boundary: a cutoff older
// than every transition deletes nothing, anchors included.
func TestPruneTransitionsNoOldRows(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for i := 0; i < 3; i++ {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO transitions
				 (resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
				 VALUES ('monitor', 'api', NULL, 'UP', ?, 0, 'check')`,
				FormatTime(retentionBase.Add(time.Duration(i+1)*time.Hour))); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed transitions: %v", err)
	}

	rep, err := db.Prune(ctx, PrunePolicy{TransitionsBefore: retentionBase})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("Prune report = %+v, want an empty report", rep)
	}
	if n := countRows(t, db, "transitions"); n != 3 {
		t.Errorf("transitions rows = %d, want 3", n)
	}
}

// retainedTransitionIDs returns every retained transitions.id in ascending order.
func retainedTransitionIDs(t *testing.T, db *DB) []int64 {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT id FROM transitions ORDER BY id`)
	if err != nil {
		t.Fatalf("select transition ids: %v", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan transition id: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate transition ids: %v", err)
	}
	return ids
}

// TestPruneRecordsReplayFloor is the fix for the anchor-created SSE replay gap:
// pruning keeps one anchor per resource, so the retained ids are sparse and
// MIN(id) cannot tell a resuming client that an interior event is gone. The
// durable floor must be the highest id ever deleted, must survive a restart,
// and must never move backwards.
func TestPruneRecordsReplayFloor(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")

	var opened []*DB
	open := func() *DB {
		t.Helper()
		db, err := Open(path)
		if err != nil {
			t.Fatalf("Open %s: %v", path, err)
		}
		opened = append(opened, db)
		return db
	}
	t.Cleanup(func() {
		for _, db := range opened {
			_ = db.Close()
		}
	})

	db := open()

	// The reviewer's [1,3,4] shape: a's only old row is id 1, so it is a's
	// anchor; b's old rows are 2 and 3, so 3 is b's anchor and 2 is the deleted
	// interior id; 4 is fresh and always retained.
	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		insert := func(resourceID string, at time.Time) error {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO transitions
				 (resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
				 VALUES ('monitor', ?, NULL, 'UP', ?, 0, 'check')`,
				resourceID, FormatTime(at))
			return err
		}
		if err := insert("a", retentionBase.Add(-3*time.Hour)); err != nil { // 1
			return err
		}
		if err := insert("b", retentionBase.Add(-4*time.Hour)); err != nil { // 2
			return err
		}
		if err := insert("b", retentionBase.Add(-2*time.Hour)); err != nil { // 3
			return err
		}
		return insert("a", retentionBase.Add(time.Hour)) // 4
	})
	if err != nil {
		t.Fatalf("seed transitions: %v", err)
	}
	before := retainedTransitionIDs(t, db)
	if want := []int64{1, 2, 3, 4}; !slices.Equal(before, want) {
		t.Fatalf("seeded ids = %v, want %v", before, want)
	}

	rep, err := db.Prune(ctx, PrunePolicy{TransitionsBefore: retentionBase})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if rep.Transitions != 1 {
		t.Errorf("Prune deleted %d transitions, want 1 (id 2 only)", rep.Transitions)
	}

	retained := retainedTransitionIDs(t, db)
	if want := []int64{1, 3, 4}; !slices.Equal(retained, want) {
		t.Fatalf("retained ids = %v, want %v (sparse: 2 deleted)", retained, want)
	}

	floor, found, err := db.ReplayFloor(ctx)
	if err != nil {
		t.Fatalf("ReplayFloor: %v", err)
	}
	if !found || floor != 2 {
		t.Fatalf("ReplayFloor = (%d, %v), want (2, true)", floor, found)
	}

	// Every deleted id is at or below the floor: that is what makes a cursor at
	// or above the floor safely replayable.
	deleted := make(map[int64]bool, len(before))
	for _, id := range before {
		deleted[id] = true
	}
	for _, id := range retained {
		delete(deleted, id)
	}
	for id := range deleted {
		if id > floor {
			t.Errorf("deleted id %d is above the floor %d", id, floor)
		}
	}

	// The floor is durable: it survives closing and reopening the database.
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db = open()
	if floor, found, err = db.ReplayFloor(ctx); err != nil {
		t.Fatalf("ReplayFloor after reopen: %v", err)
	}
	if !found || floor != 2 {
		t.Fatalf("ReplayFloor after reopen = (%d, %v), want (2, true)", floor, found)
	}

	// A rerun with the same cutoff deletes nothing and leaves the floor alone.
	rep, err = db.Prune(ctx, PrunePolicy{TransitionsBefore: retentionBase})
	if err != nil {
		t.Fatalf("second Prune: %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("second Prune report = %+v, want an empty report", rep)
	}
	if floor, found, err = db.ReplayFloor(ctx); err != nil {
		t.Fatalf("ReplayFloor after rerun: %v", err)
	}
	if !found || floor != 2 {
		t.Fatalf("ReplayFloor after rerun = (%d, %v), want (2, true)", floor, found)
	}

	// A later cutoff deletes higher ids (a's fresh row 4 becomes a's anchor and
	// c's newest row 6 is c's anchor, so 1 and 5 go) and the floor advances to
	// the highest one. It must never move backwards.
	err = db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for _, at := range []time.Time{
			retentionBase.Add(90 * time.Minute),  // 5
			retentionBase.Add(100 * time.Minute), // 6, c's anchor
		} {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO transitions
				 (resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
				 VALUES ('monitor', 'c', NULL, 'UP', ?, 0, 'check')`,
				FormatTime(at)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed later transitions: %v", err)
	}

	later := retentionBase.Add(2 * time.Hour)
	rep, err = db.Prune(ctx, PrunePolicy{TransitionsBefore: later})
	if err != nil {
		t.Fatalf("later Prune: %v", err)
	}
	if rep.Transitions != 2 {
		t.Errorf("later Prune deleted %d transitions, want 2 (ids 1 and 5)", rep.Transitions)
	}
	if floor, found, err = db.ReplayFloor(ctx); err != nil {
		t.Fatalf("ReplayFloor after later prune: %v", err)
	}
	if !found || floor != 5 {
		t.Fatalf("ReplayFloor after later prune = (%d, %v), want (5, true)", floor, found)
	}
	if retained = retainedTransitionIDs(t, db); !slices.Equal(retained, []int64{3, 4, 6}) {
		t.Errorf("retained ids after later prune = %v, want [3 4 6]", retained)
	}

	// And again: a no-delete run never lowers it.
	rep, err = db.Prune(ctx, PrunePolicy{TransitionsBefore: later})
	if err != nil {
		t.Fatalf("final Prune: %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("final Prune report = %+v, want an empty report", rep)
	}
	if floor, found, err = db.ReplayFloor(ctx); err != nil {
		t.Fatalf("ReplayFloor after final prune: %v", err)
	}
	if !found || floor != 5 {
		t.Fatalf("ReplayFloor after final prune = (%d, %v), want (5, true)", floor, found)
	}

	// A fresh database is seeded by migration 3 with a floor of 0: the row is
	// present, and no cursor is below it, so nothing resyncs until a prune
	// deletes an event.
	if floor, found, err = openTempDB(t).ReplayFloor(ctx); err != nil {
		t.Fatalf("ReplayFloor on a fresh database: %v", err)
	}
	if !found || floor != 0 {
		t.Errorf("ReplayFloor on a fresh database = (%d, %v), want (0, true)", floor, found)
	}
}

// TestPruneReplayFloorMalformedMetadata pins the failure contract: a stored
// floor that is not a number is an error, never a silent 0 — a 0 would
// under-resync every client — and the prune that would raise it fails whole, so
// the delete and the floor still commit together.
func TestPruneReplayFloorMalformedMetadata(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	// A non-anchor old row exists, so the chunk delete and the floor write both
	// run; a's anchor is the newer row and survives.
	insertTransition(t, db, "a", retentionBase.Add(-3*time.Hour))
	insertTransition(t, db, "a", retentionBase.Add(-2*time.Hour))

	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Migration 3 seeds the row, so overwrite it rather than insert.
		_, err := tx.ExecContext(ctx,
			`INSERT INTO metadata (key, value) VALUES (?, ?)
			 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
			keyReplayFloor, "not-a-floor")
		return err
	})
	if err != nil {
		t.Fatalf("seed malformed floor: %v", err)
	}

	if _, _, err := db.ReplayFloor(ctx); err == nil {
		t.Fatal("ReplayFloor with a malformed value = nil error, want an error")
	}

	rep, err := db.Prune(ctx, PrunePolicy{TransitionsBefore: retentionBase})
	if err == nil {
		t.Fatalf("Prune with a malformed floor = (%+v, nil), want an error", rep)
	}
	if rep != (PruneReport{}) {
		t.Errorf("Prune report = %+v, want no committed deletions", rep)
	}
	if n := countRows(t, db, "transitions"); n != 2 {
		t.Errorf("transitions rows = %d, want 2: the chunk must roll back with the floor write", n)
	}
}

// TestReplayFloorLegacyBootstrap covers the upgrade path: a database written by
// the release that pruned before replay_floor existed can already contain
// anchor-created ID gaps, and with no floor row those holes are invisible to a
// reconnecting client (MIN(id) still names a retained row at or below its
// cursor). Migration 3 must seed the floor from the AUTOINCREMENT high-water
// mark, which is an upper bound on every id pre-floor pruning deleted.
func TestReplayFloorLegacyBootstrap(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")

	db := openV2Database(t, path)

	// Six old transitions; the previous release could have pruned any of them.
	var ids []int64
	for i := 0; i < 6; i++ {
		ids = append(ids, insertTransition(t, db, "a", retentionBase.Add(-time.Duration(6-i)*time.Hour)))
	}
	if want := []int64{1, 2, 3, 4, 5, 6}; !slices.Equal(ids, want) {
		t.Fatalf("seeded ids = %v, want %v", ids, want)
	}
	high := ids[len(ids)-1]

	// Without migration 3 there is no floor row, so the eventual hole reads as
	// "nothing was ever deleted": exactly the bug this migration closes.
	if floor, found, err := db.ReplayFloor(ctx); err != nil || found || floor != 0 {
		t.Fatalf("ReplayFloor on the v2 database = (%d, %v, %v), want (0, false, nil)", floor, found, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close v2 database: %v", err)
	}

	// Pre-floor pruning: delete interior rows directly through the raw pool,
	// leaving [1,3,4,6] with ids 2 and 5 gone and sqlite_sequence untouched.
	deleted := []int64{2, 5}
	raw := openRawPool(t, path, false)
	if _, err := raw.ExecContext(ctx,
		`DELETE FROM transitions WHERE id IN (?, ?)`, deleted[0], deleted[1]); err != nil {
		t.Fatalf("simulate pre-floor pruning: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw write pool: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("Open upgraded database: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })

	if versions := appliedVersions(t, upgraded); !slices.Equal(versions, allMigrationVersions()) {
		t.Fatalf("versions after upgrade = %v, want %v", versions, allMigrationVersions())
	}
	if retained := retainedTransitionIDs(t, upgraded); !slices.Equal(retained, []int64{1, 3, 4, 6}) {
		t.Fatalf("retained ids = %v, want [1 3 4 6]: the legacy hole must survive the upgrade", retained)
	}

	floor, found, err := upgraded.ReplayFloor(ctx)
	if err != nil {
		t.Fatalf("ReplayFloor after upgrade: %v", err)
	}
	if !found || floor != high {
		t.Fatalf("ReplayFloor after upgrade = (%d, %v), want (%d, true): seeded from sqlite_sequence", floor, found, high)
	}
	// Every id the old release deleted is strictly below the seeded floor, so a
	// client resuming from any of them is resynced rather than replayed across
	// the hole. Retained anchors below the floor (1 and 3) resync too: they are
	// the documented "anchor below a deleted id" case, and the bootstrap
	// deliberately makes that trade once.
	for _, id := range deleted {
		if id >= floor {
			t.Errorf("deleted id %d is not below the floor %d", id, floor)
		}
	}
	if floor != high {
		t.Errorf("floor = %d, want the high-water mark %d", floor, high)
	}
}
