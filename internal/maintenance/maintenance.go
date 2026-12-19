// Package maintenance keeps the durable history healthy while the daemon runs:
// it catches warm rollups up to the last closed bucket and then prunes expired
// rows (§8.2–§8.4, D-RET, D-RUP).
//
// The pass is deliberately boring. Rollups run before pruning, so a result that
// is about to be deleted has already been reduced to availability seconds; a
// failure stops the cycle before the prune and is retried on the next tick,
// because every step is idempotent. Cleanup runs through the store's single
// writer, so it can never block a check handler for longer than one bounded
// chunk, and a killed process leaves a consistent database that the next run
// converges on without special recovery (§8.4).
package maintenance

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/rollup"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

const (
	// maxBucketsPerCycle bounds how much warm history one cycle rolls per
	// resource. A daemon that was stopped for a week catches up over several
	// ticks instead of stalling startup work or holding the writer for an
	// unbounded burst (D-RUP). Normal operation needs one or two buckets.
	maxBucketsPerCycle = 24

	// maxTransitionsPerWindow and maxObservationsPerWindow mirror the history
	// API's caps. They are truncation signals here, not endpoints: a window
	// that reaches one is split in half and rolled in sub-windows rather than
	// rolled from an incomplete query (which would publish a false figure).
	maxTransitionsPerWindow  = 20000
	maxObservationsPerWindow = 300000

	// seedBuckets is how far before the first cutoff the warm tier starts when
	// no watermark exists: the maintenance pass claims the two most recent
	// closed buckets and nothing older. A fresh database therefore does not
	// pretend to have warm history for the whole retained window (D-RUP).
	seedBuckets = 2

	// maxLateCommitLag bounds how far the stored watermark may sit behind the
	// rolled target. The lag is the repair window: every bucket inside it is
	// re-rolled on the next cycle, so a check that started inside a closed
	// bucket still commits into a row that gets repaired. It is bounded so a
	// pathological timeout cannot turn each tick into a full-tier rewrite.
	maxLateCommitLag = 24 * time.Hour
)

// Policy is the resolved retention policy one cycle applies (§8.1, D-RET,
// D-RUP). The durations are retention periods, not cutoffs: zero means "keep
// forever", which is the documented default for transitions and incidents.
//
// Bucket and CleanupInterval must be positive. The runner substitutes the
// documented defaults when either is non-positive, so an omitted or
// hand-constructed policy still cleans up instead of disabling itself.
type Policy struct {
	// Results, Intervals, Rollups, Transitions, Incidents and Silences are the
	// retention periods for their tables. Zero keeps the table forever.
	Results     time.Duration
	Intervals   time.Duration
	Rollups     time.Duration
	Transitions time.Duration
	Incidents   time.Duration
	Silences    time.Duration
	// Bucket is the width of one warm rollup bucket.
	Bucket time.Duration
	// LateCommitWindow is the widest delay between a check starting and its
	// transition becoming durable: the maximum timeout over the monitors that
	// run one. A check that started inside a closed bucket can commit after the
	// cycle read that bucket, and the row is only repaired by re-rolling it, so
	// the watermark lags by at least this window (see lateCommitLag). Zero is
	// legal: a configuration with no enabled check, or one whose timeouts all
	// fit inside a bucket, leaves the lag at one bucket.
	LateCommitWindow time.Duration
	// CleanupInterval is the delay from the end of one cycle to the start of the next.
	// While a capped cycle leaves closed buckets (target.Before(cutoff)), Run
	// shortens the wait after a successful pass to min(CleanupInterval, Bucket)
	// and falls back to CleanupInterval after a failed pass.
	CleanupInterval time.Duration
	// AttemptsWindow is how long the notification attempt ledger is kept. It is
	// the rate-limit window, not a retention period chosen by the operator: an
	// attempt inside that window is still counted by the budget, so deleting it
	// would reset the limit. Zero keeps the ledger forever (Prune's zero-cutoff
	// rule); the daemon always supplies a positive value.
	AttemptsWindow time.Duration
}

// lateCommitLag is how far the catch-up point sits behind the rolled target.
//
// One bucket is not enough on its own: a check may start just before a bucket
// closes and commit its transition well after the cycle has read and rolled
// that bucket, and the delay is bounded by the check's timeout, not by the
// bucket width. A valid timeout longer than the bucket would therefore leave
// the late transition in an already-rolled bucket that the watermark has moved
// past — the wrong figure stays frozen for good. The lag covers the widest
// timeout instead.
//
// The lag is a whole number of buckets because the tier tiles from the
// watermark, so the window rounds up. It is bounded at maxLateCommitLag, except
// that one bucket is the floor: a bucket wider than the bound cannot lag less
// than its own width.
func lateCommitLag(bucket, window time.Duration) time.Duration {
	if window > maxLateCommitLag {
		window = maxLateCommitLag
	}
	buckets := int64(1)
	if window > bucket {
		buckets = int64((window-1)/bucket) + 1
	}
	if most := int64(maxLateCommitLag / bucket); buckets > most {
		buckets = most
	}
	if buckets < 1 {
		buckets = 1
	}
	return time.Duration(buckets) * bucket
}

// Store is the slice of the store the maintenance pass needs. It is an
// interface so a test can inject a failure at one step without a real fault,
// and so the pass has no way to reach any other table than the ones it owns.
type Store interface {
	// ResourceIDs lists every resource with transition history, ordered.
	ResourceIDs(ctx context.Context) ([]model.ResourceRef, error)
	// LastTransitionBefore is the state anchor for the window that starts at
	// the given instant.
	LastTransitionBefore(ctx context.Context, kind model.ResourceKind, id string, at time.Time) (*model.Transition, error)
	// TransitionsBetween returns one resource's transitions inside a window.
	TransitionsBetween(ctx context.Context, kind model.ResourceKind, id string, from, to time.Time, limit int) ([]model.Transition, error)
	// ObservationsBetween returns a monitor's result timestamps inside a
	// window.
	ObservationsBetween(ctx context.Context, monitorID string, from, to time.Time, limit int) ([]time.Time, error)
	// WriteRollups upserts warm buckets; it is idempotent.
	WriteRollups(ctx context.Context, rows []store.Rollup) error
	// RollupWatermark reports how far the warm tier has caught up; ok is false
	// when no cycle has ever recorded one.
	RollupWatermark(ctx context.Context) (time.Time, bool, error)
	// RollupBucket reports the width the warm rows were written with; ok is
	// false when it was never recorded.
	RollupBucket(ctx context.Context) (time.Duration, bool, error)
	// SetRollupState records the catch-up point and its bucket width together
	// after a successful cycle.
	SetRollupState(ctx context.Context, t time.Time, bucket time.Duration) error
	// ClearRollups deletes every warm row, chunked and rerunnable, so a width
	// change can rebuild the tier instead of overlapping it.
	ClearRollups(ctx context.Context) (int64, error)
	// Prune deletes expired rows, chunked and rerunnable.
	Prune(ctx context.Context, p store.PrunePolicy) (store.PruneReport, error)
}

// Report is what one successful cycle did: how many resources it visited, how
// many warm rows it wrote, the rollup window it covered, and the prune counts.
type Report struct {
	// Resources is the number of resources the cycle considered.
	Resources int
	// Rollups is the number of warm bucket rows written (inserted or updated).
	Rollups int
	// From and To are the half-open rollup window the cycle covered.
	From time.Time
	To   time.Time
	// Watermark is the catch-up point after the cycle.
	Watermark time.Time
	// Pruned counts the rows retention deleted.
	Pruned store.PruneReport
	// A capped pass left closed buckets to roll.
	catchUpAfter time.Duration
}

// Runner executes maintenance cycles on a schedule. It is safe to call Cycle
// directly; Run is the daemon loop around it.
type Runner struct {
	store  Store
	clk    clock.Clock
	policy func() Policy
	log    *slog.Logger
}

// New builds a Runner. policy is called once per cycle, so a reloaded
// configuration takes effect without recreating the runner; a nil policy
// disables maintenance (the runner still exists, but Cycle is a no-op). A nil
// logger discards records.
func New(st Store, clk clock.Clock, policy func() Policy, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Runner{store: st, clk: clk, policy: policy, log: log}
}

// Run starts immediately and re-reads the cleanup interval after every cycle.
// While behind, wait at most one bucket between bounded passes. Otherwise a
// cleanup interval longer than the per-cycle advance can grow the lag forever.
func (r *Runner) Run(ctx context.Context) {
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		rep, err := r.Cycle(ctx)
		wait := r.interval()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.log.Error("maintenance cycle failed", "error", err)
		} else if rep.catchUpAfter > 0 {
			wait = min(wait, rep.catchUpAfter)
		}

		select {
		case <-ctx.Done():
			return
		case <-r.clk.After(wait):
		}
	}
}

// Cycle rolls warm history up to the last closed bucket and then applies
// retention. Rollups always run before pruning, so deleting a result can never
// lose the availability it contributed to (§8.2, D-RET). Source-data pruning is
// bounded by the post-cycle watermark on every cycle: rows at or after it are
// still rollup input, or are the bucket the next cycle recomputes, so a catch-up
// that lags the retention period cannot have its unrolled hours deleted
// underneath it. That keeps the result and transition cutoffs at or before the
// watermark and leaves interval, rollup and incident cutoffs on the wall clock.
// A seeding cycle is no exception: its seed is the start of the next roll's
// window, so rows at or after the seed are input even before anything has been
// rolled. Rows older than the seed are never rolled and stay governed by
// wall-clock retention.
//
// A fresh database has no watermark. The first cycle seeds it to
// cutoff-2*bucket under the configured width and rolls nothing: the warm tier
// starts at the first maintenance run, not at the beginning of the retained
// window, and the next cycle claims those two recent closed buckets.
//
// Subsequent cycles catch up from the watermark, but the stored watermark
// deliberately lags the rolled window by the late-commit window (see
// lateCommitLag): a check that started inside a closed bucket can commit after
// the cycle read that bucket, and the delay is bounded by the check's timeout,
// not by the bucket width. The next cycle re-rolls every bucket inside the lag,
// and the idempotent upsert repairs the rows in place instead of duplicating
// them. The catch-up point advances by fewer than maxBucketsPerCycle buckets per
// cycle, so one tick's work stays bounded. The watermark still moves only after
// every resource succeeded, so a crash between the writes and the watermark
// simply recomputes buckets that the upsert replaces unchanged.
//
// A change of rollup_bucket is a rebuild, not a catch-up: rows from the old
// width tile the same time differently, so keeping them would make warm history
// sum overlapping buckets twice. The cycle clears the rollups table and reseeds
// the watermark at cutoff-2*bucket under the new width, rolling nothing that
// cycle; the next cycle rebuilds the tier at the new width.
//
// A nil policy disables maintenance and Cycle returns a zero report. A
// non-positive bucket or cleanup interval is replaced by the documented
// default rather than treated as an error.
func (r *Runner) Cycle(ctx context.Context) (Report, error) {
	if r.policy == nil {
		return Report{}, nil
	}
	p := r.policy()
	bucket := p.Bucket
	if bucket <= 0 {
		bucket = config.DefaultRollupBucket
	}
	// How far the stored watermark stays behind the rolled target. The roll of
	// any bucket inside that lag is repeated next cycle, which is what repairs a
	// transition committed into it after this cycle's read.
	lag := lateCommitLag(bucket, p.LateCommitWindow)

	if err := ctx.Err(); err != nil {
		return Report{}, fmt.Errorf("maintenance: cycle: %w", err)
	}

	now := r.clk.Now()
	cutoff := now.Truncate(bucket)

	var rep Report
	wm, hasWatermark, err := r.store.RollupWatermark(ctx)
	if err != nil {
		return rep, err
	}
	storedBucket, hasBucket, err := r.store.RollupBucket(ctx)
	if err != nil {
		return rep, err
	}

	switch {
	case !hasWatermark:
		// First run: claim the recent past and nothing older.
		seed := cutoff.Add(-seedBuckets * bucket)
		if err := r.store.SetRollupState(ctx, seed, bucket); err != nil {
			return rep, err
		}
		rep.Watermark = seed

	case !hasBucket || storedBucket != bucket:
		// The bucket width changed (or was never recorded). Rows written at
		// the old width tile the same time differently, so extending them
		// would leave overlapping buckets that hourly history sums twice.
		// Drop the warm tier, reseed it under the new width and roll nothing
		// this cycle; the next cycle rebuilds from the seed.
		if _, err := r.store.ClearRollups(ctx); err != nil {
			return rep, err
		}
		seed := cutoff.Add(-seedBuckets * bucket)
		if err := r.store.SetRollupState(ctx, seed, bucket); err != nil {
			return rep, err
		}
		rep.Watermark = seed

	default:
		// The window must be wider than the lag, or the frontier could never
		// advance: every cycle would re-roll the same span and store the same
		// point back. The width is the cap plus the lag being re-rolled, so the
		// frontier still advances by at most maxBucketsPerCycle-1 buckets.
		span := maxBucketsPerCycle + int(lag/bucket) - 1
		target := wm.Add(time.Duration(span) * bucket)
		if target.After(cutoff) {
			target = cutoff
		}
		rep.From, rep.To, rep.Watermark = wm, target, wm

		if target.After(wm) {
			if window := target.Sub(wm); window < bucket {
				return rep, fmt.Errorf("maintenance: cycle: window %s..%s is shorter than bucket width %s",
					wm.UTC().Format(time.RFC3339Nano), target.UTC().Format(time.RFC3339Nano), bucket)
			} else if window%bucket != 0 || cutoff.Sub(wm)%bucket != 0 {
				return rep, fmt.Errorf("maintenance: cycle: window %s..%s is not aligned to bucket width %s",
					wm.UTC().Format(time.RFC3339Nano), target.UTC().Format(time.RFC3339Nano), bucket)
			}
			if err := ctx.Err(); err != nil {
				return rep, fmt.Errorf("maintenance: cycle: %w", err)
			}
			refs, err := r.store.ResourceIDs(ctx)
			if err != nil {
				return rep, err
			}
			for _, ref := range refs {
				if err := ctx.Err(); err != nil {
					return rep, fmt.Errorf("maintenance: cycle: %w", err)
				}
				n, err := r.rollResource(ctx, ref, wm, target, bucket)
				if err != nil {
					return rep, err
				}
				rep.Resources++
				rep.Rollups += n
			}

			// Only now, with every resource written, does the catch-up point
			// move. A failure above leaves it behind the committed rows, and
			// the next cycle rewrites them idempotently.
			if err := ctx.Err(); err != nil {
				return rep, fmt.Errorf("maintenance: cycle: %w", err)
			}
			// Leave the late-commit lag behind: a check that started inside a
			// bucket up to that long ago may still commit into it after the
			// read above. The next cycle re-rolls every bucket inside the lag
			// and the idempotent upsert repairs them in place. The watermark
			// never moves backwards, so a lag wider than the rolled window
			// simply holds the frontier where it is.
			next := target.Add(-lag)
			if next.Before(wm) {
				next = wm
			}
			if err := r.store.SetRollupState(ctx, next, bucket); err != nil {
				return rep, err
			}
			rep.Watermark = next
			if target.Before(cutoff) {
				rep.catchUpAfter = bucket
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return rep, fmt.Errorf("maintenance: cycle: %w", err)
	}
	// The post-cycle watermark is the frontier on every path, including the
	// seeding paths: the seed is the start of the next roll's window.
	pruned, err := r.store.Prune(ctx, prunePolicy(p, now, rep.Watermark))
	if err != nil {
		return rep, err
	}
	rep.Pruned = pruned
	return rep, nil
}

// rollResource rolls one resource over [from, to). Resources with no history in
// the window — no anchor before it and no transitions inside it — are skipped:
// writing a bucket for them would publish UNKNOWN as if it were observed
// history.
func (r *Runner) rollResource(ctx context.Context, ref model.ResourceRef, from, to time.Time, bucket time.Duration) (int, error) {
	buckets, err := r.rollWindow(ctx, ref, from, to, bucket, true)
	if err != nil {
		return 0, err
	}
	if len(buckets) == 0 {
		return 0, nil
	}
	out := make([]store.Rollup, len(buckets))
	width := int64(bucket / time.Second)
	for i, b := range buckets {
		out[i] = store.Rollup{
			ResourceKind:       ref.Kind,
			ResourceID:         ref.ID,
			BucketStart:        b.Start,
			BucketSeconds:      width,
			UpSeconds:          b.Up,
			DownSeconds:        b.Down,
			UnknownSeconds:     b.Unknown,
			MaxGapSeconds:      b.MaxGap,
			Observations:       b.Observations,
			FirstObservationAt: b.FirstObservationAt,
			LastObservationAt:  b.LastObservationAt,
		}
	}
	if err := r.store.WriteRollups(ctx, out); err != nil {
		return 0, err
	}
	return len(out), nil
}

// rollWindow computes complete buckets, or one partial bucket when a dense
// bucket was split. Partial buckets stay in memory until both halves succeed.
// top is true only for a resource's whole window: an entirely unobserved
// resource is skipped there, while recursive splits preserve uncovered
// sub-windows as UNKNOWN buckets so splitting never changes the result.
// Recursive splits read from the read-only pool without a single snapshot
// transaction and rely on lateCommitLag for late-commit repair, matching the
// existing unsplit read model.
func (r *Runner) rollWindow(ctx context.Context, ref model.ResourceRef, from, to time.Time, bucket time.Duration, top bool) ([]rollup.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("maintenance: roll %s %s: %w", ref.Kind, ref.ID, err)
	}
	span := to.Sub(from)
	if top && span < bucket {
		return nil, fmt.Errorf("maintenance: roll %s %s: window %s..%s is shorter than bucket width %s",
			ref.Kind, ref.ID, from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano), bucket)
	}
	prev, err := r.store.LastTransitionBefore(ctx, ref.Kind, ref.ID, from)
	if err != nil {
		return nil, err
	}
	// Store bounds are inclusive at whole-second precision. The next
	// bucket's first second must not count against this read's limit.
	last := to.Add(-time.Second)
	rows, err := r.store.TransitionsBetween(ctx, ref.Kind, ref.ID, from, last, maxTransitionsPerWindow)
	if err != nil {
		return nil, err
	}
	if len(rows) >= maxTransitionsPerWindow {
		return r.splitWindow(ctx, ref, from, to, bucket)
	}
	if top && prev == nil && len(rows) == 0 {
		// Skip resources with no history at all. An empty sub-window of a
		// resource that has history elsewhere still contributes its
		// uncovered buckets to the combined result.
		return nil, nil
	}

	var observations []time.Time
	if ref.Kind == model.KindMonitor {
		observations, err = r.store.ObservationsBetween(ctx, ref.ID, from, last, maxObservationsPerWindow)
		if err != nil {
			return nil, err
		}
		if len(observations) >= maxObservationsPerWindow {
			return r.splitWindow(ctx, ref, from, to, bucket)
		}
	} else {
		// A group's observations are its in-window transitions.
		observations = make([]time.Time, len(rows))
		for i := range rows {
			observations[i] = rows[i].At
		}
	}

	if prev != nil {
		rows = append([]model.Transition{*prev}, rows...)
	}
	return rollup.Buckets(ref.Kind, rows, observations, from, to, min(span, bucket)), nil
}

func (r *Runner) splitWindow(ctx context.Context, ref model.ResourceRef, from, to time.Time, bucket time.Duration) ([]rollup.Bucket, error) {
	span := to.Sub(from)
	step := bucket
	if span <= bucket {
		step = time.Second
	}
	half := (span / 2).Truncate(step)
	if half == 0 {
		if span > bucket {
			return nil, fmt.Errorf("maintenance: roll %s %s: window %s..%s is not aligned to bucket width %s",
				ref.Kind, ref.ID, from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano), bucket)
		}
		return nil, fmt.Errorf("maintenance: roll %s %s: query limit reached within one second at %s",
			ref.Kind, ref.ID, store.FormatTime(from))
	}
	mid := from.Add(half)
	left, err := r.rollWindow(ctx, ref, from, mid, bucket, false)
	if err != nil {
		return nil, err
	}
	right, err := r.rollWindow(ctx, ref, mid, to, bucket, false)
	if err != nil {
		return nil, err
	}
	if span <= bucket {
		// Each partial window returns exactly one row, even when empty.
		return []rollup.Bucket{rollup.Join(left[0], right[0])}, nil
	}
	return append(left, right...), nil
}

// prunePolicy turns retention periods into the store's absolute cutoffs. A zero
// period leaves its cutoff zero, which the store reads as "keep forever" —
// never as "delete everything before the zero time" (D-RET).
//
// Results and transitions are rollup input, so their cutoffs are also bounded by
// the catch-up frontier — the post-cycle watermark, or the seed on a seeding
// cycle. The watermark is deliberately the late-commit window before the rolled
// target (or, on a seed, the start of the two buckets the next cycle rolls):
// every source row at or after it is therefore still rollup input, or is inside
// the repair window that the next cycle re-rolls, and pruning must stop there.
// Without the clamp, source retention can outrun a bounded catch-up — a
// 24-bucket-per-cycle cap under a cleanup interval longer than the retention
// period would delete hours that were never rolled, losing their warm
// availability permanently.
//
// A zero watermark means no frontier is known, so the wall-clock cutoff stands
// unclamped. Rows older than a non-zero watermark are never rolled, so the clamp
// never defers their retention past the wall clock.
//
// Intervals, rollups, incidents, silences and attempts are not clamped:
// intervals are derived history, rollups are the warm tier being filled,
// incidents and silences are independent of rollup input, and attempts are the
// rate-limit window.
func prunePolicy(p Policy, now, watermark time.Time) store.PrunePolicy {
	var cut store.PrunePolicy
	if p.Results > 0 {
		cut.ResultsBefore = sourceCutoff(now, p.Results, watermark)
	}
	if p.Intervals > 0 {
		cut.IntervalsBefore = now.Add(-p.Intervals)
	}
	if p.Rollups > 0 {
		cut.RollupsBefore = now.Add(-p.Rollups)
	}
	if p.Transitions > 0 {
		cut.TransitionsBefore = sourceCutoff(now, p.Transitions, watermark)
	}
	if p.Incidents > 0 {
		cut.IncidentsBefore = now.Add(-p.Incidents)
	}
	if p.Silences > 0 {
		cut.SilencesBefore = now.Add(-p.Silences)
	}
	// The attempt ledger is the rate-limit window. Its cutoff is never clamped
	// by the rollup watermark: it is not rollup input, and it must not outlive
	// the window an active budget still counts.
	if p.AttemptsWindow > 0 {
		cut.AttemptsBefore = now.Add(-p.AttemptsWindow)
	}
	return cut
}

// sourceCutoff is the wall-clock cutoff for a table that is rollup input,
// pulled back to the catch-up frontier (a seed counts as one) when it is older.
// A zero watermark means no frontier is known, so the wall-clock cutoff stands.
func sourceCutoff(now time.Time, period time.Duration, watermark time.Time) time.Time {
	cut := now.Add(-period)
	if !watermark.IsZero() && watermark.Before(cut) {
		cut = watermark
	}
	return cut
}

// interval is the wait before the next cycle. A nil policy is disabled, and a
// non-positive interval means the documented default.
func (r *Runner) interval() time.Duration {
	if r.policy == nil {
		return config.DefaultCleanupInterval
	}
	if d := r.policy().CleanupInterval; d > 0 {
		return d
	}
	return config.DefaultCleanupInterval
}
