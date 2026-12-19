package notify

// The send deadline is a hard gate, not only a context bound (§9.3). A charge
// that completes after the deadline must not start a provider: the attempt is
// already durable, but a script executed after the bound is a side effect the
// deadline exists to prevent.

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// snapshot copies the recorded deliveries under the provider's lock.
func (p *pvProvider) snapshot() []delivery {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]delivery(nil), p.calls...)
}

// jobSnapshot is one job row as the deadline gate leaves it.
type jobSnapshot struct {
	state     string
	attempts  int
	next      string
	lastError string
}

func readJobSnapshot(t *testing.T, db *store.DB) jobSnapshot {
	t.Helper()
	var (
		s          jobSnapshot
		next, last sql.NullString
	)
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT state, attempts, next_attempt_at, last_error FROM notification_jobs`).
		Scan(&s.state, &s.attempts, &next, &last); err != nil {
		t.Fatalf("read job: %v", err)
	}
	s.next, s.lastError = next.String, last.String
	return s
}

// elapsedDeadlineDispatcher wires one destination whose send budget is spent
// between the charge and the send: the store advances the clock by timeout after
// the reservation commits.
func elapsedDeadlineDispatcher(t *testing.T, timeout time.Duration, maxAttempts int) (*store.DB, *clock.Fake, *pvProvider, *Dispatcher) {
	t.Helper()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	dest.Timeout = timeout
	dest.MaxAttempts = maxAttempts
	dest.RetryDelay = time.Second
	cfg := deadlineConfig(dest)
	cfg.Notifications.MaxAttempts = maxAttempts
	cfg.Notifications.RetryDelay = dest.RetryDelay

	prov := &pvProvider{}
	d := NewDispatcher(cfg, &deadlineFaultStore{Store: db, clk: clk, postCharge: timeout}, clk, discardLogger())
	d.send = prov.send
	return db, clk, prov, d
}

// TestElapsedSendDeadlineSkipsTheProvider: the clock reaches the deadline
// between the charge and the send. The reservation already charged the attempt,
// so it stays spent, but the provider is never started; the job is queued at the
// reservation's fallback and carries the fixed diagnostic.
func TestElapsedSendDeadlineSkipsTheProvider(t *testing.T) {
	const timeout = 2 * time.Second
	ctx := context.Background()
	db, clk, prov, d := elapsedDeadlineDispatcher(t, timeout, 5)
	mgr := NewManager(d.cfg, db, clk, discardLogger())
	recordOneIncident(t, mgr, pvBase)

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 0 {
		t.Fatalf("provider calls = %d, want 0: the deadline had already elapsed", got)
	}

	// The charge is durable and the counter advanced with it.
	if got := pvCount(t, db, `SELECT count(*) FROM notification_attempts`); got != 1 {
		t.Errorf("recorded attempts = %d, want 1 (the reservation charged before the gate)", got)
	}
	job := readJobSnapshot(t, db)
	if job.state != store.JobQueued || job.attempts != 1 {
		t.Errorf("job = state %q attempts %d, want queued/1", job.state, job.attempts)
	}
	// The fallback is the reservation's: send deadline + retry delay, rounded up.
	want := store.FormatTimeCeil(pvBase.Add(timeout).Add(time.Second))
	if job.next != want {
		t.Errorf("next_attempt_at = %q, want the send deadline + retry delay %q", job.next, want)
	}
	if job.lastError != "delivery deadline elapsed before the send started" {
		t.Errorf("last_error = %q, want the fixed diagnostic", job.lastError)
	}
}

// TestElapsedSendDeadlineAtMaxAttemptsFails: the skipped attempt is the last one
// the budget allows, so the job is terminal instead of queued. It still carries
// the fixed diagnostic, and the provider is never started.
func TestElapsedSendDeadlineAtMaxAttemptsFails(t *testing.T) {
	const timeout = 2 * time.Second
	ctx := context.Background()
	db, clk, prov, d := elapsedDeadlineDispatcher(t, timeout, 1)
	mgr := NewManager(d.cfg, db, clk, discardLogger())
	recordOneIncident(t, mgr, pvBase)

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 0 {
		t.Fatalf("provider calls = %d, want 0: the deadline had already elapsed", got)
	}
	job := readJobSnapshot(t, db)
	if job.state != store.JobFailed || job.attempts != 1 {
		t.Errorf("job = state %q attempts %d, want failed/1", job.state, job.attempts)
	}
	if job.next != "" {
		t.Errorf("next_attempt_at = %q, want NULL for a terminal job", job.next)
	}
	if job.lastError != "delivery deadline elapsed before the send started" {
		t.Errorf("last_error = %q, want the fixed diagnostic", job.lastError)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_attempts`); got != 1 {
		t.Errorf("recorded attempts = %d, want 1", got)
	}
}

// TestSendBeforeTheDeadlineStillRuns is the control: a charge-to-send gap shorter
// than the budget leaves the deadline ahead, so the provider runs and the attempt
// accounting is the ordinary one.
func TestSendBeforeTheDeadlineStillRuns(t *testing.T) {
	const timeout = 2 * time.Second
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	dest.Timeout = timeout
	dest.MaxAttempts = 5
	dest.RetryDelay = time.Second
	cfg := deadlineConfig(dest)

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &pvProvider{}
	// 1s of the 2s budget is spent before the send: still inside the deadline.
	d := NewDispatcher(cfg, &deadlineFaultStore{Store: db, clk: clk, postCharge: time.Second}, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	calls := prov.snapshot()
	if len(calls) != 1 {
		t.Fatalf("provider calls = %d, want 1: the send started before the deadline", len(calls))
	}
	if !calls[0].sendDeadline.Equal(pvBase.Add(timeout)) {
		t.Errorf("delivery deadline = %s, want %s", calls[0].sendDeadline, pvBase.Add(timeout))
	}
	job := readJobSnapshot(t, db)
	if job.state != store.JobDelivered || job.attempts != 1 {
		t.Errorf("job = state %q attempts %d, want delivered/1", job.state, job.attempts)
	}
	if job.lastError != "" {
		t.Errorf("last_error = %q, want empty for a delivered job", job.lastError)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_attempts`); got != 1 {
		t.Errorf("recorded attempts = %d, want 1", got)
	}
}
