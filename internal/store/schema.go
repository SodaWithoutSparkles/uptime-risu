package store

import (
	"context"
	"database/sql"
	"fmt"
)

// keyConfigGeneration is the metadata key holding the single global
// configuration generation counter (§6.6).
const keyConfigGeneration = "config_generation"

// keyConfigFingerprint is the metadata key holding the fingerprint of the
// configuration that produced the stored generation (D-REL). It is absent on a
// database written before the reload phase: the engine treats that as an
// upgrade and records the current configuration without bumping the
// generation.
const keyConfigFingerprint = "config_fingerprint"

// keyConfigGenerationStartedAt is the metadata key holding the instant the
// semantic generation currently in force started (D11.2).
//
// Boot re-derives hysteresis counters from the results observed under the
// current generation. The generation's own start is not recoverable from the
// results, because a reload can bump the generation without writing any row, so
// it is persisted when the generation is applied.
//
// The row is absent on a database written before D11.2, and that absence is the
// upgrade signal: the true start of a generation already in force cannot be
// reconstructed, so boot stamps itself as the boundary once, which starts the
// restored counters at zero exactly once. From then on the boundary is exact.
// No migration seeds the row: seeding it at upgrade time would need a
// timestamp, and the only trustworthy one is the injected clock at boot.
const keyConfigGenerationStartedAt = "config_generation_started_at"

// keyConfigGenerationResultID is the metadata key holding the insertion
// watermark of the generation boundary (D11.2): the largest results.id that
// existed when the generation started, or "0" when none did.
//
// It exists because timestamps cannot separate two results observed in the same
// wall second: results.at has second precision, so a failure recorded just
// before a reload compares equal to the reload's start and would be restored as
// evidence for the new configuration. results.id is strictly increasing
// (AUTOINCREMENT), so "id > watermark" separates exactly the rows written after
// the boundary. The watermark row is written in the same transaction as
// keyConfigGenerationStartedAt and is only usable together with it.
//
// D12.2 added results.config_generation, which is what makes the attribution
// exact: a check admitted before a reload can complete after it with an id above
// this watermark, in the reload's own wall second. The watermark is kept as a
// compatibility bound beside the generation filter, not as the deciding one.
const keyConfigGenerationResultID = "config_generation_result_id"

const (
	keyLegacyResultDiagnosticID = "legacy_result_diagnostic_id"
	keyLegacyJobDiagnosticID    = "legacy_job_diagnostic_id"
)

// migration is one numbered schema change. Its statements are applied in a
// single transaction together with the schema_migrations row that records it,
// so a database can never show a version it did not fully reach.
type migration struct {
	version    int
	name       string
	statements []string
}

// schemaMigrations is ordered; new migrations are appended, never edited. A
// released migration is immutable because databases in the field have already
// applied it.
var schemaMigrations = []migration{
	{version: 1, name: "initial schema", statements: schemaV1},
	{version: 2, name: "incidents and notifications", statements: schemaV2},
	{version: 3, name: "replay floor", statements: schemaV3},
	{version: 4, name: "durable group repairs", statements: schemaV4},
	{version: 5, name: "result config generation", statements: schemaV5},
	{version: 6, name: "notification attempt events", statements: schemaV6},
	{version: 7, name: "transitions window index", statements: schemaV7},
	{version: 8, name: "seed notification attempt ledger", statements: schemaV8},
	{version: 9, name: "attempt age index", statements: schemaV9},
	{version: 10, name: "legacy diagnostic boundaries", statements: schemaV10},
	{version: 11, name: "durable sink work", statements: schemaV11},
	{version: 12, name: "rollup observation boundaries", statements: schemaV12},
	{version: 13, name: "result disposition on restart", statements: schemaV13},
	{version: 14, name: "observation times after retention", statements: schemaV14},
}

// testMigrateAfterStatement is a test seam: when non-nil it runs after each
// migration statement executes, inside the migration transaction. Returning an
// error aborts the transaction, simulating a process failure part-way through
// an upgrade. It is nil in production, so migration behavior is unchanged.
//
// §8.4: interrupted-migration tests use this to stop a migration mid-way and
// prove that the partial changes and the version row roll back together.
var testMigrateAfterStatement func(version, statement int) error

const createSchemaMigrations = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	applied_at TEXT    NOT NULL
)`

// migrate applies every migration this database has not seen yet (all of them
// in one transaction) and records each one in schema_migrations. Reopening an
// up-to-date database is a no-op.
//
// applied_at comes from the injected clock (D23), so a test can pin the
// migration timestamp instead of racing the machine clock (§14.1, Phase 7
// interrupted-migration tests).
func (db *DB) migrate(ctx context.Context) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, createSchemaMigrations); err != nil {
			return fmt.Errorf("store: create schema_migrations: %w", err)
		}

		applied := map[int]bool{}
		rows, err := tx.QueryContext(ctx, `SELECT version FROM schema_migrations`)
		if err != nil {
			return fmt.Errorf("store: read applied migrations: %w", err)
		}
		for rows.Next() {
			var version int
			if err := rows.Scan(&version); err != nil {
				rows.Close()
				return fmt.Errorf("store: read applied migrations: %w", err)
			}
			applied[version] = true
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("store: read applied migrations: %w", err)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: read applied migrations: %w", err)
		}

		// A database written by a newer release must be rejected, not silently
		// opened with migrations this binary does not know: the schema would be
		// missing whatever that release added, and running the older binary
		// would let it write against a shape it does not understand.
		newest := 0
		for _, m := range schemaMigrations {
			if m.version > newest {
				newest = m.version
			}
		}
		for version := range applied {
			if version > newest {
				return fmt.Errorf(
					"store: schema_migrations records version %d, newer than the newest known migration %d: database was written by a newer release",
					version, newest)
			}
		}

		for _, m := range schemaMigrations {
			if applied[m.version] {
				continue
			}
			for i, stmt := range m.statements {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("store: migration %d (%s): %w", m.version, m.name, err)
				}
				if testMigrateAfterStatement != nil {
					if err := testMigrateAfterStatement(m.version, i); err != nil {
						return fmt.Errorf("store: migration %d (%s) interrupted after statement %d: %w", m.version, m.name, i, err)
					}
				}
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
				m.version, FormatTime(db.clk.Now())); err != nil {
				return fmt.Errorf("store: record migration %d: %w", m.version, err)
			}
		}
		return nil
	})
}

// schemaV1 is the Phase 0 schema (§8.1).
//
// Timestamps are TEXT in RFC 3339 UTC form (§10.1). Enum-valued columns
// (resource_kind, state, cause, result_class, ...) are deliberately *not*
// guarded by CHECK constraints: the spec enumerates their values in prose
// (§5.4.1, §5.4.3, §6.6) but adds no CHECK to any DDL, and a CHECK here would
// turn every future state or result class into a migration that must rewrite
// the table. The Go types in internal/model are the constraint.
var schemaV1 = []string{
	// The unified transition log (§6.6). Monitors and groups share it so the
	// SSE stream has one monotonic event ID across both kinds.
	//
	// AUTOINCREMENT is required, not incidental. A bare SQLite rowid is
	// MAX(rowid)+1, so it restarts at 1 once retention empties the table and
	// reissues IDs clients have already seen; Last-Event-ID replay would then
	// silently skip or duplicate events. AUTOINCREMENT keeps accepting IDs
	// above every ID ever issued, across restarts and retention (§6.6, §10.3,
	// D14). transitions.id is the only event counter in the system.
	`CREATE TABLE transitions (
		id                INTEGER PRIMARY KEY AUTOINCREMENT,
		resource_kind     TEXT    NOT NULL,
		resource_id       TEXT    NOT NULL,
		from_state        TEXT,
		to_state          TEXT    NOT NULL,
		at                TEXT    NOT NULL,
		config_generation INTEGER NOT NULL,
		cause             TEXT    NOT NULL
	)`,
	`CREATE INDEX transitions_resource_idx
		ON transitions (resource_kind, resource_id, id)`,

	// One row per observed state period, closed on transition (§8.1).
	//
	// A transition row and the interval row it closes are written in the SAME
	// transaction: writing them separately leaves a window in which the
	// transition log claims a change the interval table does not reflect,
	// which corrupts availability for exactly the period an operator is
	// investigating (§8.1). Callers must not split the two.
	//
	// state_intervals is an index over the transition log, not an independent
	// record: availability must be answerable from transitions alone (§8.2).
	`CREATE TABLE state_intervals (
		id                INTEGER PRIMARY KEY AUTOINCREMENT,
		resource_kind     TEXT    NOT NULL,
		resource_id       TEXT    NOT NULL,
		state             TEXT    NOT NULL,
		start_at          TEXT    NOT NULL,
		end_at            TEXT,
		config_generation INTEGER NOT NULL
	)`,
	`CREATE INDEX state_intervals_resource_start_idx
		ON state_intervals (resource_kind, resource_id, start_at)`,
	// At most one open interval (end_at IS NULL) per resource: a resource
	// cannot be in two states at once, and a partial index makes that
	// unrepresentable rather than merely discouraged (§8.1).
	`CREATE UNIQUE INDEX state_intervals_open_uq
		ON state_intervals (resource_kind, resource_id) WHERE end_at IS NULL`,

	// Hot history: full-resolution check results (§8.2).
	`CREATE TABLE results (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		monitor_id   TEXT    NOT NULL,
		at           TEXT    NOT NULL,
		latency_ms   INTEGER NOT NULL,
		result_class TEXT    NOT NULL,
		ok           INTEGER NOT NULL,
		error        TEXT,
		metadata     TEXT
	)`,
	`CREATE INDEX results_monitor_at_idx ON results (monitor_id, at)`,

	// Incident lifecycle records (§9.1).
	`CREATE TABLE incidents (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		resource_kind   TEXT    NOT NULL,
		resource_id     TEXT    NOT NULL,
		opened_at       TEXT    NOT NULL,
		resolved_at     TEXT,
		acknowledged_at TEXT,
		result_class    TEXT,
		cause           TEXT
	)`,
	`CREATE INDEX incidents_resource_opened_idx ON incidents (resource_id, opened_at)`,

	// Durable notification jobs and their delivery state (§9.3). Notification
	// delivery is Phase 4; only the rows are fixed here.
	`CREATE TABLE notification_jobs (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		incident_id     INTEGER,
		destination     TEXT    NOT NULL,
		state           TEXT    NOT NULL,
		attempts        INTEGER NOT NULL DEFAULT 0,
		next_attempt_at TEXT,
		payload         TEXT,
		created_at      TEXT    NOT NULL
	)`,

	// Warm history: pre-aggregated availability buckets (§8.2, §8.3).
	`CREATE TABLE rollups (
		resource_id       TEXT    NOT NULL,
		resource_kind     TEXT    NOT NULL,
		bucket_start      TEXT    NOT NULL,
		bucket_seconds    INTEGER NOT NULL,
		up_seconds        INTEGER NOT NULL,
		down_seconds      INTEGER NOT NULL,
		unknown_seconds   INTEGER NOT NULL,
		max_gap_seconds   INTEGER NOT NULL,
		observations      INTEGER NOT NULL,
		PRIMARY KEY (resource_id, bucket_start, bucket_seconds)
	)`,

	// Schema and runtime metadata; holds the configuration generation counter
	// (§8.1).
	`CREATE TABLE metadata (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
	// Seeded here, not lazily: ConfigGeneration must never have to distinguish
	// "no configuration applied yet" from "row missing".
	`INSERT INTO metadata (key, value) VALUES ('` + keyConfigGeneration + `', '0')`,
}

// schemaV2 is the Phase 4 incident and notification schema (§9.1, §9.3).
//
// ALTER TABLE is used for notification_jobs, not a table rewrite: the Phase 0
// shape is already in the field, and a rewrite would discard the rows a
// database already holds.
var schemaV2 = []string{
	// Delivery outcome and routing fields (§9.3). event and result_class are
	// what the dispatcher and the per-class rate limit classify a job by;
	// delivered_at is the delivery record that coalescing and rate limiting
	// read; last_error is the bounded failure diagnostic.
	`ALTER TABLE notification_jobs ADD COLUMN event TEXT`,
	`ALTER TABLE notification_jobs ADD COLUMN result_class TEXT`,
	`ALTER TABLE notification_jobs ADD COLUMN delivered_at TEXT`,
	`ALTER TABLE notification_jobs ADD COLUMN last_error TEXT`,

	// At most one open incident per resource (§9.1): incident dedup is a schema
	// invariant, not only an OpenIncident check, so a concurrent writer cannot
	// open a second one.
	`CREATE UNIQUE INDEX incidents_open_uq
		ON incidents (resource_kind, resource_id) WHERE resolved_at IS NULL`,
	`CREATE INDEX incidents_opened_idx ON incidents (opened_at)`,

	// Alert suppression (§9.1). A silence suppresses delivery only; nothing
	// here can alter an incident or resource state.
	`CREATE TABLE silences (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		resource_kind TEXT NOT NULL,
		resource_id   TEXT NOT NULL,
		created_at    TEXT NOT NULL,
		until_at      TEXT NOT NULL,
		reason        TEXT
	)`,
	`CREATE INDEX silences_resource_idx
		ON silences (resource_kind, resource_id, until_at)`,
}

// schemaV3 seeds the durable SSE replay floor (keyReplayFloor) on databases
// written before the floor existed.
//
// Retention has always kept one anchor transition per resource, so a database
// from the previous release can already contain anchor-created ID gaps (pruning
// [1,2,3,4] with anchors 1 and 3 left [1,3,4] and deleted 2). Such a database has
// no replay_floor row, which reads as 0, so a reconnecting client whose cursor
// sits below a deleted interior event would be replayed across the hole forever —
// MIN(id) still returns a retained row at or below the cursor.
//
// sqlite_sequence.seq is the highest transitions.id ever issued (AUTOINCREMENT),
// so it is an upper bound on every id pre-floor pruning can have deleted. Seeding
// the floor from it makes every cursor below the high-water mark resync exactly
// once after the upgrade; ids above it are retained and unaffected. Clients
// reconnecting above the mark replay normally.
//
// On a brand-new database the sqlite_sequence row for transitions is absent (the
// table has never been inserted into), so COALESCE yields 0: a floor that resyncs
// nothing below id 1 and is raised by the first prune that deletes rows. On an
// upgraded database whose transitions table is empty but was pruned, the seq row
// survives and still supplies the upper bound.
var schemaV3 = []string{
	`INSERT INTO metadata (key, value)
	 SELECT '` + keyReplayFloor + `',
	        CAST(COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'transitions'), 0) AS TEXT)`,
}

// schemaV4 makes a failed group repair durable (D11.3).
//
// A group evaluation whose transition write fails is remembered only in memory
// by the engine. Without a durable row a daemon restart forgets it: the parent
// stays UP forever because nothing re-evaluates it and the child's state has
// already been committed. One row per group is enough — the repair is "evaluate
// this group again with cause", and the newest cause is the one a retry carries.
// created_at records when the repair was first recorded; a re-persist updates the
// cause and keeps that first timestamp, because the restart guarantee is about
// the original failure, not about the latest retry.
//
// The D11.2 generation boundary needs no DDL here: it is one more metadata row
// (keyConfigGenerationStartedAt), created by the writer that starts a
// generation, and its absence is the pre-D11.2 upgrade signal.
var schemaV4 = []string{
	`CREATE TABLE pending_group_evaluations (
		group_id   TEXT PRIMARY KEY,
		cause      TEXT NOT NULL,
		created_at TEXT NOT NULL
	)`,
}

// schemaV5 records the configuration generation each result was observed under
// (D12.2).
//
// Before this column, boot could only separate the current generation's results
// from the previous one's by timestamp and insertion watermark. Neither is
// exact: results.at has second precision, and a check admitted before a reload
// can complete after it — with a rows id above the watermark, in the reload's
// own wall second. The generation a check was ADMITTED under is the fact that
// decides which configuration the observation belongs to, so it is stored on
// the row.
//
// Existing rows keep the 0 default: the generation they were observed under
// cannot be reconstructed. Boot reads only the current generation's rows, so
// once the stored generation is 1 or more those legacy rows stop counting —
// which is the conservative reset D11.2's upgrade path already defines for a
// database that predates the boundary.
var schemaV5 = []string{
	`ALTER TABLE results ADD COLUMN config_generation INTEGER NOT NULL DEFAULT 0`,
}

// schemaV6 records notification delivery attempts as immutable events (§9.3).
//
// The per-destination rate limit is a budget on attempts, not on successful
// deliveries: a failing destination retries, and if only delivered rows counted
// the budget would never be consumed. A job row cannot carry that count either:
// one job that fails and is retried max_attempts times makes several attempts,
// so a per-job marker would consume one unit no matter how often it ran. One row
// per real provider call is what makes "rate_limit per window" mean attempts.
//
// ReserveAttempt writes an event in the same writer transaction that reads the
// job's destination and result_class (normalised to an empty string when NULL)
// from the job row, so the event carries the routing the job was written with.
// The reservation happens immediately before the send: an attempt the provider
// actually received consumes budget even when the outcome write never lands.
// Rows are never updated: a later suppression cannot erase an attempt that
// already happened. Retention prunes them by at through
// PrunePolicy.AttemptsBefore, independently of the incident cutoff (§8.4).
var schemaV6 = []string{
	`CREATE TABLE notification_attempts (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		destination  TEXT NOT NULL,
		result_class TEXT NOT NULL,
		at           TEXT NOT NULL
	)`,
	// The rate-limit read is exactly (destination, result_class, at >= since).
	`CREATE INDEX notification_attempts_window_idx
		ON notification_attempts (destination, result_class, at)`,
}

// schemaV7 indexes the time range of the history reads (§8.2, §8.4).
//
// transitions_resource_idx is (resource_kind, resource_id, id): it finds one
// resource, but id is insertion order, not time, so the two windowed reads —
// LastTransitionBefore (at < from) and TransitionsBetween (from <= at <= to) —
// had no range to seek and walked every transition of the resource. On a
// long-lived resource the empty-window query still cost its whole log, which is
// a read amplification the anonymous history route can trigger (§4.4, D9.3).
//
// The column order mirrors the reads: the two equality columns first, then the
// range column. id is the rowid, so every index entry ends with it implicitly,
// which is also why the predecessor's `at DESC, id DESC` order can be read
// straight off a backward scan.
var schemaV7 = []string{
	`CREATE INDEX transitions_window_idx
		ON transitions (resource_kind, resource_id, at)`,
}

// schemaV8 seeds the attempt ledger from the deliveries a v5 database already
// holds (§9.3).
//
// Migration 6 starts the ledger empty, so immediately after the upgrade a
// destination that had just delivered could be handed a fresh
// notification.rate_limit budget although the window had not elapsed — the
// budget would reset once at the upgrade instead of being enforced. A delivered
// job is the evidence that a notification was sent, and delivered_at is its
// time, so one event per delivered job reconstructs the window exactly as the
// attempt that produced it would have.
//
// Only delivered rows seed: a failed job of the previous release recorded no
// send evidence the rate limit ever counted, and a delivered row without
// delivered_at has no time to attribute. Rows written after the upgrade cannot
// be affected: the migration runs once, before any new attempt is recorded.
//
// The backfill is the per-second difference between the delivered rows and the
// ledger rows. For v6 inputs the old writer recorded the attempt and
// delivered_at in the same second, so a charge at that exact timestamp is
// evidence that one of the deliveries at that second was already counted; any
// other second has no ledger row and is pre-ledger evidence that must seed.
// Matching the timestamp, not just the pair, is what stops one v6 charge from
// suppressing every v5 delivery for that destination/class.
//
// Within one second, the delivered rows are ranked by id (the insertion order
// the old writer charged in) and every rank above the existing ledger count is
// seeded. Two deliveries and one charge in the same second therefore keep one
// seed instead of dropping both: the charge explains exactly one delivery, and
// the second delivery was a real attempt the window had consumed. A second with
// at least as many charges as deliveries seeds nothing, so a counted delivery is
// never counted twice.
//
// The count is scoped per (destination, result_class, delivered_at) so a charge
// for destination B cannot suppress the seed for destination A. The decision
// compares recorded event times, not the current clock, so a clock change (a
// rollback included) cannot turn one case into the other.
//
// Databases opened by release a415f70 already ran the previous, global form of
// this migration. Those rows stay as they are: the duplicate charges it may have
// written cannot be distinguished retroactively, and no later migration can
// repair them. They are harmless once they age out of the rate-limit window.
//
// The same applies to this corrected form: a database that already applied the
// earlier per-timestamp form is already at version 8, so the seed does not run
// again and keeps that form's same-second under-count until those charges age
// out of the rate-limit window. Databases that upgrade from v5/v6 get the
// corrected count.
var schemaV8 = []string{
	`INSERT INTO notification_attempts (destination, result_class, at)
	 SELECT seeded.destination, seeded.class, seeded.delivered_at
	   FROM (
	     SELECT destination, class, delivered_at,
	            ROW_NUMBER() OVER (
	              PARTITION BY destination, class, delivered_at ORDER BY id
	            ) AS delivered_rank
	       FROM (
	         SELECT id, destination, COALESCE(result_class, '') AS class, delivered_at
	           FROM notification_jobs
	          WHERE state = 'delivered' AND delivered_at IS NOT NULL
	       )
	   ) AS seeded
	  WHERE seeded.delivered_rank > (
	          SELECT count(*) FROM notification_attempts a
	           WHERE a.destination = seeded.destination
	             AND a.result_class = seeded.class
	             AND a.at = seeded.delivered_at
	        )`,
}

// schemaV9 indexes the attempt ledger by age (§8.4, §9.3).
//
// notification_attempts_window_idx starts with (destination, result_class),
// which is what the rate-limit read seeks. Retention prunes by at alone
// (AttemptsBefore), so that index offers the prune nothing to seek and every
// expired-row chunk scans the whole ledger. An index on at makes the range
// seekable, so pruning costs the expired rows rather than the table.
var schemaV9 = []string{
	`CREATE INDEX notification_attempts_at_idx ON notification_attempts (at)`,
}

// schemaV10 records which rows predate the diagnostic sanitization fixes.
// Both IDs are AUTOINCREMENT, so new rows remain distinguishable even with
// backdated timestamps or after retention. The original rows stay on disk.
var schemaV10 = []string{
	`INSERT INTO metadata (key, value)
	 SELECT '` + keyLegacyResultDiagnosticID + `', COALESCE(MAX(id), 0) FROM results`,
	`INSERT INTO metadata (key, value)
	 SELECT '` + keyLegacyJobDiagnosticID + `', COALESCE(MAX(id), 0) FROM notification_jobs`,
}

// schemaV11 makes the delivery of a committed transition to the incident
// manager durable (finding 1).
//
// The engine used to hand a transition to the sink after the commit and lose
// the incident and its notification jobs whenever the sink's store read or
// write failed; nothing retried. The pending row is written in the SAME
// transaction as the transition, so a committed transition that still owes the
// sink a delivery is never invisible: either both rows exist or neither does.
//
// transition_id is the primary key: one transition is delivered once, and the
// transition id is also the order the manager needs for a resource (an old
// transition that arrives late could open or resolve the wrong incident). The
// store keeps the observation context the sink call needs (result_class and
// diagnostic) so a restart can deliver without the engine's in-memory state.
//
// No index: the table holds only work that has not been delivered yet, the boot
// load reads it whole, and a successful delivery deletes the row immediately.
var schemaV11 = []string{
	`CREATE TABLE pending_sink_transitions (
		transition_id INTEGER PRIMARY KEY,
		resource_kind TEXT NOT NULL,
		resource_id   TEXT NOT NULL,
		result_class  TEXT NOT NULL,
		diagnostic    TEXT NOT NULL
	)`,
}

// schemaV12 records each warm bucket's first and last observation instants
// (finding 6).
//
// A bucket's max_gap_seconds is the longest gap between observations INSIDE the
// bucket, so the hourly history under-reports the true resolution across a
// bucket edge: two buckets that each held two observations a second apart could
// hide a gap of almost two hours between them. The edge instants are what a
// reader needs to measure that gap, and they are not derivable from the
// aggregate columns.
//
// The columns are nullable and are NOT backfilled. A bucket written before this
// migration keeps NULL, and so does a bucket whose source observation times
// retention has already pruned by the time it is rolled. NULL means "no edge
// times", not "no observations": max_gap_seconds and observations stay valid,
// and a reader must leave the cross-bucket gap unmeasured rather than invent one.
var schemaV12 = []string{
	`ALTER TABLE rollups ADD COLUMN first_obs_at TEXT`,
	`ALTER TABLE rollups ADD COLUMN last_obs_at TEXT`,
}

// A rejected check and a missed deadline while already DOWN leave no
// transition. Older rows cannot distinguish these cases and keep NULL.
var schemaV13 = []string{
	`ALTER TABLE results ADD COLUMN disposition TEXT`,
}

// A heartbeat may outlive its raw history. Save only its time in the same
// transaction as the delete, regardless of chunk boundaries or deletion order.
var schemaV14 = []string{
	`CREATE TABLE pruned_check_times (
		monitor_id TEXT PRIMARY KEY,
		at TEXT NOT NULL
	) WITHOUT ROWID`,
	`CREATE TRIGGER remember_pruned_check AFTER DELETE ON results
	 WHEN OLD.disposition IS NOT '` + ResultSuperseded + `'
	 BEGIN
		INSERT INTO pruned_check_times (monitor_id, at) VALUES (OLD.monitor_id, OLD.at)
		ON CONFLICT(monitor_id) DO UPDATE SET at = excluded.at WHERE excluded.at > at;
	 END`,
}
