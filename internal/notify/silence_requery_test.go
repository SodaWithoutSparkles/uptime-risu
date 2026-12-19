package notify

// Overlapping silences (§9.1). The store answers with the silence that covers
// the instant longest. A read can still outlast that silence, so the dispatcher
// re-queries once at the fresh instant before it decides to deliver.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// requeryStore delegates to the wrapped Store, records the instant each silence
// lookup used, and advances the fake clock after the first lookup. That models
// a store read that outlasts the silence it returned: the dispatcher's post-read
// clock is past the returned silence's until_at.
type requeryStore struct {
	Store
	clk   *clock.Fake
	step  time.Duration
	mu    sync.Mutex
	at    []time.Time
	reads int
}

func (s *requeryStore) ActiveSilence(ctx context.Context, kind model.ResourceKind, id string, at time.Time) (*store.Silence, bool, error) {
	s.mu.Lock()
	s.at = append(s.at, at)
	s.reads++
	first := s.reads == 1
	s.mu.Unlock()

	si, ok, err := s.Store.ActiveSilence(ctx, kind, id, at)
	if first {
		s.clk.Advance(s.step)
	}
	return si, ok, err
}

func (s *requeryStore) queries() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.at...)
}

// TestOverlappingSilenceRequeriedAfterTheRead: the newest silence expires while
// the lookup runs and an older, longer silence still covers the instant. The
// job must stay silenced: one expired row is not evidence that nothing covers
// the delivery any more.
func TestOverlappingSilenceRequeriedAfterTheRead(t *testing.T) {
	clk := clock.NewFake(pvBase)
	st := &fakeStore{clk: clk}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, pvBase,
		testData(model.KindMonitor, "m0", model.StateUp, model.StateDown))
	// Insertion order is what the fake returns backwards: the later (short)
	// silence is answered first, exactly as a newest-first read would.
	st.addSilence(model.KindMonitor, "m0", pvBase.Add(2*time.Hour))
	st.addSilence(model.KindMonitor, "m0", pvBase.Add(30*time.Second))

	slow := &requeryStore{Store: st, clk: clk, step: 31 * time.Second}
	prov := &fakeProvider{}
	d := NewDispatcher(coalesceConfig(0), slow, clk, discardLogger())
	d.send = prov.send

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.callCount(); got != 0 {
		t.Fatalf("provider calls = %d, want 0: the older silence still covers the delivery", got)
	}
	if got := st.countJobs(store.JobSilenced); got != 1 {
		t.Errorf("silenced jobs = %d, want 1", got)
	}
	got := slow.queries()
	if len(got) != 2 {
		t.Fatalf("silence lookups = %v, want the original read and one re-query", got)
	}
	if !got[0].Equal(pvBase) {
		t.Errorf("first lookup at = %s, want %s", got[0], pvBase)
	}
	if !got[1].Equal(pvBase.Add(31 * time.Second)) {
		t.Errorf("re-query at = %s, want the post-read instant %s", got[1], pvBase.Add(31*time.Second))
	}
}

// TestOverlappingSilenceAllExpiredDuringTheRead: the returned silence expired in
// the read and the re-query finds nothing covering the instant, so the delivery
// goes ahead. The job must not be terminally silenced on a stale answer.
func TestOverlappingSilenceAllExpiredDuringTheRead(t *testing.T) {
	clk := clock.NewFake(pvBase)
	st := &fakeStore{clk: clk}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, pvBase,
		testData(model.KindMonitor, "m0", model.StateUp, model.StateDown))
	st.addSilence(model.KindMonitor, "m0", pvBase.Add(30*time.Second))
	st.addSilence(model.KindMonitor, "m0", pvBase.Add(20*time.Second))

	slow := &requeryStore{Store: st, clk: clk, step: 31 * time.Second}
	prov := &fakeProvider{}
	d := NewDispatcher(coalesceConfig(0), slow, clk, discardLogger())
	d.send = prov.send

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1: both silences expired during the read", got)
	}
	if got := st.countJobs(store.JobSilenced); got != 0 {
		t.Errorf("silenced jobs = %d, want 0", got)
	}
	if got := st.countJobs(store.JobDelivered); got != 1 {
		t.Errorf("delivered jobs = %d, want 1", got)
	}
}

// TestNoSilenceIsUnchanged is the control: with no silence at all the delivery
// path is exactly as before, and no re-query happens.
func TestNoSilenceIsUnchanged(t *testing.T) {
	clk := clock.NewFake(pvBase)
	st := &fakeStore{clk: clk}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, pvBase,
		testData(model.KindMonitor, "m0", model.StateUp, model.StateDown))

	slow := &requeryStore{Store: st, clk: clk, step: 31 * time.Second}
	prov := &fakeProvider{}
	d := NewDispatcher(coalesceConfig(0), slow, clk, discardLogger())
	d.send = prov.send

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
	if got := st.countJobs(store.JobDelivered); got != 1 {
		t.Errorf("delivered jobs = %d, want 1", got)
	}
	if got := slow.queries(); len(got) != 1 {
		t.Errorf("silence lookups = %v, want exactly one", got)
	}
}

// TestActiveSilenceRequeriedOnlyOnce: a silence that keeps expiring during the
// re-query cannot make the dispatcher spin. One re-query, then the decision
// stands.
func TestActiveSilenceRequeriedOnlyOnce(t *testing.T) {
	clk := clock.NewFake(pvBase)
	st := &fakeStore{clk: clk}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, pvBase,
		testData(model.KindMonitor, "m0", model.StateUp, model.StateDown))
	// Each row expires shortly after the instant the read uses, so every answer
	// is stale by the time the dispatcher re-checks the clock.
	st.addSilence(model.KindMonitor, "m0", pvBase.Add(30*time.Second))

	slow := &requeryStore{Store: st, clk: clk, step: 31 * time.Second}
	prov := &fakeProvider{}
	d := NewDispatcher(coalesceConfig(0), slow, clk, discardLogger())
	d.send = prov.send

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := slow.queries(); len(got) != 2 {
		t.Errorf("silence lookups = %v, want at most the original and one re-query", got)
	}
}
