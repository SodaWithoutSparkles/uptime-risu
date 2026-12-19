package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// keyRollupWatermark is the metadata key holding the instant up to which warm
// rollups have been written (D-RUP). Catch-up on boot resumes from here, so a
// restart does not recompute every bucket in the retained window.
const keyRollupWatermark = "rollup_watermark"

// keyRollupBucket is the metadata key holding the width, in whole seconds, of
// the warm buckets the watermark was written with (D-RUP). It is recorded with
// the watermark so a cycle can tell that rollup_bucket changed: rows from the
// old width tile the same time differently and would overlap the new rows, so
// the warm tier must be rebuilt instead of extended.
const keyRollupBucket = "rollup_bucket_seconds"

// keyReplayFloor is the metadata key holding the highest transitions.id
// retention has ever deleted (D-RET, §10.3). It is the SSE replay floor: an
// anchor preserved per resource makes the retained ids sparse, so MIN(id) alone
// cannot see that an interior event was pruned. Every id at or below the floor is
// unreplayable — deleted, or a preserved anchor below a deleted id — and every id
// above it is retained.
const keyReplayFloor = "replay_floor"

// rollupWriteChunk bounds how many rollup rows one writer transaction upserts.
// A chunk is committable alone, so an interrupted catch-up leaves the buckets it
// already wrote in place and the watermark behind them; the next run rewrites
// those buckets idempotently (D-RUP).
const rollupWriteChunk = 500

// Rollup is one warm availability bucket: a closed time span reduced to whole
// seconds of availability and the observation evidence behind it (D-RUP, §8.2).
//
// It is a durable row, not a query result: BucketStart is persisted with
// FormatTime, and (ResourceID, BucketStart, BucketSeconds) identifies the row.
// ResourceKind is stored alongside the identity because the same identifier
// space is shared by monitors and groups; reading a bucket always filters on
// both kind and id.
type Rollup struct {
	// ResourceKind discriminates the row owner: KindMonitor or KindGroup.
	ResourceKind model.ResourceKind
	// ResourceID is the resource's stable identifier (§4.4).
	ResourceID string
	// BucketStart is the bucket's inclusive lower edge, in UTC.
	BucketStart time.Time
	// BucketSeconds is the bucket width in whole seconds.
	BucketSeconds int64
	// UpSeconds counts UP and DEGRADED time in the bucket: DEGRADED is
	// available (§8.3).
	UpSeconds int64
	// DownSeconds counts DOWN time in the bucket.
	DownSeconds int64
	// UnknownSeconds counts UNKNOWN and uncovered time in the bucket. UNKNOWN
	// is excluded from both up and down; it is neither evidence of availability
	// nor of failure (§8.3).
	UnknownSeconds int64
	// MaxGapSeconds is the longest gap between consecutive observations inside
	// the bucket, or the bucket width when fewer than two fall inside it
	// (§8.3.1).
	MaxGapSeconds int64
	// Observations is the number of observation instants inside the bucket.
	Observations int64
	// FirstObservationAt and LastObservationAt are the earliest and latest
	// observation instants inside the bucket. They let a reader measure the gap
	// that crosses a bucket boundary. A zero value is stored as NULL: the bucket
	// has no observation, or it predates the columns and its source instants
	// have been pruned. Absence is not evidence of a missing observation, only
	// of missing edge times (§8.3.1).
	FirstObservationAt time.Time
	LastObservationAt  time.Time
}

// WriteRollups upserts warm rollup rows in chunks, one writer transaction per
// chunk (D-RUP). It is idempotent: writing the same rows twice leaves one row
// per (resource_id, bucket_start, bucket_seconds) with the values from the last
// write. Rolling up an already-rolled bucket is therefore a no-op in content,
// which is what makes catch-up safe to rerun.
//
// ResourceKind is part of the update as well as the insert. The table's primary
// key is (resource_id, bucket_start, bucket_seconds); identifiers are globally
// unique across kinds, so a conflict cannot change the owner, but keeping the
// stored kind in step with the caller's value means a corrected kind is applied
// rather than silently retained from the first write.
//
// An empty slice is a no-op. Empty kind or id, or a non-positive bucket width,
// is a programming error rather than a row the schema could represent.
func (db *DB) WriteRollups(ctx context.Context, rows []Rollup) error {
	for _, r := range rows {
		if err := requireResource(r.ResourceKind, r.ResourceID, "write rollup"); err != nil {
			return err
		}
		if r.BucketSeconds <= 0 {
			return fmt.Errorf("store: write rollup for %s %s: bucket_seconds = %d, want > 0",
				r.ResourceKind, r.ResourceID, r.BucketSeconds)
		}
	}
	if len(rows) == 0 {
		return nil
	}

	for start := 0; start < len(rows); start += rollupWriteChunk {
		end := min(start+rollupWriteChunk, len(rows))
		chunk := rows[start:end]
		if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO rollups
					(resource_id, resource_kind, bucket_start, bucket_seconds,
					 up_seconds, down_seconds, unknown_seconds, max_gap_seconds,
					 observations, first_obs_at, last_obs_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (resource_id, bucket_start, bucket_seconds) DO UPDATE SET
					resource_kind   = excluded.resource_kind,
					up_seconds      = excluded.up_seconds,
					down_seconds    = excluded.down_seconds,
					unknown_seconds = excluded.unknown_seconds,
					max_gap_seconds = excluded.max_gap_seconds,
					observations    = excluded.observations,
					first_obs_at    = excluded.first_obs_at,
					last_obs_at     = excluded.last_obs_at`)
			if err != nil {
				return fmt.Errorf("store: prepare rollup upsert: %w", err)
			}
			defer stmt.Close()

			for _, r := range chunk {
				if _, err := stmt.ExecContext(ctx,
					r.ResourceID, string(r.ResourceKind), FormatTime(r.BucketStart),
					r.BucketSeconds, r.UpSeconds, r.DownSeconds, r.UnknownSeconds,
					r.MaxGapSeconds, r.Observations,
					nullableTime(r.FirstObservationAt), nullableTime(r.LastObservationAt)); err != nil {
					return fmt.Errorf("store: upsert rollup for %s %s at %s: %w",
						r.ResourceKind, r.ResourceID, FormatTime(r.BucketStart), err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// nullableTime formats an optional instant for a nullable TEXT column. The zero
// time is stored as NULL, not as year 1: absence of an instant is a fact the
// column must preserve, and a formatted zero time would read back as one.
func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return FormatTime(t)
}

// ClearRollups deletes every warm rollup row in bounded chunks, each chunk in
// its own writer transaction, and returns the number of rows deleted.
//
// It exists for a bucket-width change: rows written at the old width cannot be
// extended at the new one, because the two tilings overlap and summing both
// would count the same seconds twice. Deleting in chunks keeps the writer
// available between transactions, and an interrupted clear is safe to rerun:
// the next call starts on whatever is left (D-RUP, §8.4).
//
// The watermark and bucket metadata are not touched; the caller reseeds them
// once the old rows are gone.
func (db *DB) ClearRollups(ctx context.Context) (int64, error) {
	return db.pruneChunks(ctx, "rollups", func(ctx context.Context, tx *sql.Tx) (int64, error) {
		// rollups has no explicit id column; rowid is the row identity here.
		return execDelete(ctx, tx,
			`DELETE FROM rollups
			  WHERE rowid IN (SELECT rowid FROM rollups LIMIT ?)`,
			pruneChunkSize)
	})
}

// Rollups returns the warm buckets of one resource whose bucket_start is in
// [from, to), oldest first, at most limit rows (D-RUP).
//
// The upper bound is exclusive: buckets tile time, so a bucket starting exactly
// at `to` belongs to the next window and including it would double count the
// boundary. A limit of zero or less reads nothing rather than everything: warm
// history is still history, and history queries must never load unbounded
// datasets (§8.4). A resource with no buckets is an empty slice, not an error.
//
// The query runs on the read-only pool and never blocks the writer.
func (db *DB) Rollups(ctx context.Context, kind model.ResourceKind, id string, from, to time.Time, limit int) ([]Rollup, error) {
	if err := requireResource(kind, id, "rollups"); err != nil {
		return nil, err
	}
	if limit < 1 {
		return []Rollup{}, nil
	}

	rows, err := db.rdb.QueryContext(ctx, `
		SELECT resource_kind, resource_id, bucket_start, bucket_seconds,
		       up_seconds, down_seconds, unknown_seconds, max_gap_seconds,
		       observations, first_obs_at, last_obs_at
		  FROM rollups
		 WHERE resource_kind = ? AND resource_id = ? AND bucket_start >= ? AND bucket_start < ?
		 ORDER BY bucket_start ASC, bucket_seconds ASC
		 LIMIT ?`, string(kind), id, FormatTime(from), FormatTime(to), limit)
	if err != nil {
		return nil, fmt.Errorf("store: read rollups for %s %s: %w", kind, id, err)
	}
	defer rows.Close()

	out := make([]Rollup, 0, historyPageHint)
	for rows.Next() {
		var (
			r           Rollup
			storedKind  string
			bucketStart string
			firstObs    sql.NullString
			lastObs     sql.NullString
		)
		if err := rows.Scan(&storedKind, &r.ResourceID, &bucketStart, &r.BucketSeconds,
			&r.UpSeconds, &r.DownSeconds, &r.UnknownSeconds, &r.MaxGapSeconds,
			&r.Observations, &firstObs, &lastObs); err != nil {
			return nil, fmt.Errorf("store: scan rollup for %s %s: %w", kind, id, err)
		}
		r.ResourceKind = model.ResourceKind(storedKind)
		if r.BucketStart, err = ParseTime(bucketStart); err != nil {
			return nil, err
		}
		if firstObs.Valid {
			if r.FirstObservationAt, err = ParseTime(firstObs.String); err != nil {
				return nil, err
			}
		}
		if lastObs.Valid {
			if r.LastObservationAt, err = ParseTime(lastObs.String); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read rollups for %s %s: %w", kind, id, err)
	}
	return out, nil
}

// RollupWatermark returns the instant up to which rollups have been written and
// whether one has been recorded (D-RUP).
//
// The bool distinguishes "no watermark yet" — a database whose warm tier has
// never run, which catch-up must treat as "start from the configured window",
// not as "start at the zero time" — from a real timestamp. The zero time and
// false are the only representation of absence.
func (db *DB) RollupWatermark(ctx context.Context) (time.Time, bool, error) {
	var raw string
	err := db.rdb.QueryRowContext(ctx,
		`SELECT value FROM metadata WHERE key = ?`, keyRollupWatermark).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: read rollup watermark: %w", err)
	}
	t, err := ParseTime(raw)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: read rollup watermark: %w", err)
	}
	return t, true, nil
}

// RollupBucket returns the width the warm tier was last written with and
// whether one has been recorded (D-RUP).
//
// A database written before the width was persisted has a watermark but no
// bucket value; ok is false for it, and the caller treats that as "unknown
// width" and rebuilds the warm tier rather than guessing. The width is stored in
// whole seconds.
func (db *DB) RollupBucket(ctx context.Context) (time.Duration, bool, error) {
	var raw string
	err := db.rdb.QueryRowContext(ctx,
		`SELECT value FROM metadata WHERE key = ?`, keyRollupBucket).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("store: read rollup bucket: %w", err)
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("store: read rollup bucket %q: %w", raw, err)
	}
	if seconds <= 0 {
		return 0, false, fmt.Errorf("store: read rollup bucket: %d seconds, want > 0", seconds)
	}
	return time.Duration(seconds) * time.Second, true, nil
}

// SetRollupWatermark records how far the warm tier has been rolled up (D-RUP).
//
// It is written through the single writer, in its own transaction, after the
// buckets up to t have committed. A crash between the two leaves the watermark
// behind the buckets, and the next catch-up recomputes them idempotently rather
// than skipping a gap.
//
// It does not touch the recorded bucket width: callers that move both together
// use SetRollupState, and a test or a rewind that only moves the instant keeps
// the width the warm rows were written with.
func (db *DB) SetRollupWatermark(ctx context.Context, t time.Time) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO metadata (key, value) VALUES (?, ?)
			 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
			keyRollupWatermark, FormatTime(t)); err != nil {
			return fmt.Errorf("store: set rollup watermark: %w", err)
		}
		return nil
	})
}

// SetRollupState records the catch-up point and the bucket width it was written
// with in ONE writer transaction (D-RUP).
//
// Atomicity matters here: a cycle reads the width to decide whether the warm
// rows still tile the configured bucket. A watermark from one width paired with
// a bucket value from another would either skip the rebuild the width change
// requires or rebuild when nothing changed.
//
// The width must be positive and a whole number of seconds, which is the
// resolution rollup rows store.
func (db *DB) SetRollupState(ctx context.Context, t time.Time, bucket time.Duration) error {
	if bucket <= 0 {
		return fmt.Errorf("store: set rollup state: bucket = %s, want > 0", bucket)
	}
	if bucket%time.Second != 0 {
		return fmt.Errorf("store: set rollup state: bucket = %s, want a whole number of seconds", bucket)
	}
	seconds := strconv.FormatInt(int64(bucket/time.Second), 10)

	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		upsert := func(key, value string) error {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO metadata (key, value) VALUES (?, ?)
				 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
				key, value); err != nil {
				return fmt.Errorf("store: set rollup state (%s): %w", key, err)
			}
			return nil
		}
		if err := upsert(keyRollupWatermark, FormatTime(t)); err != nil {
			return err
		}
		return upsert(keyRollupBucket, seconds)
	})
}
