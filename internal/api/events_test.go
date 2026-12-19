package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// fakeTransitions is a TransitionReader that serves a fixed log and records how
// it was asked. onReplay runs after the replay read has been issued, which is
// how a test publishes on the bus at the exact instant the handler is inside
// its subscribe-then-replay window — the window the dedup exists for.
type fakeTransitions struct {
	oldest    int64
	hasOldest bool
	highest   int64
	floor     int64
	hasFloor  bool
	replay    []model.Transition
	err       error

	onReplay func()

	mu          sync.Mutex
	oldestCalls int
	floorCalls  int
	replayCalls int
	replayLimit int
	lastAfter   int64
	// ops is the order in which the reads were issued, so a test can assert the
	// handler's read order (the prune floor after the replay pages) rather than
	// only its outcome.
	ops []string
}

// TransitionsAfter honours afterID and limit the way store.DB does — rows above
// afterID, oldest first, at most limit — so a test can page a backlog the same
// way the handler does. onReplay fires only on the first read, which is the
// instant inside the subscribe-then-replay window the dedup test needs.
func (f *fakeTransitions) TransitionsAfter(_ context.Context, afterID int64, limit int) ([]model.Transition, error) {
	f.mu.Lock()
	first := f.replayCalls == 0
	f.replayCalls++
	f.replayLimit = limit
	f.lastAfter = afterID
	f.ops = append(f.ops, "replay")
	f.mu.Unlock()

	if f.onReplay != nil && first {
		f.onReplay()
	}
	if f.err != nil {
		return nil, f.err
	}
	if limit < 1 {
		return []model.Transition{}, nil
	}
	out := make([]model.Transition, 0, limit)
	for _, t := range f.replay {
		if t.ID <= afterID {
			continue
		}
		out = append(out, t)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *fakeTransitions) OldestTransitionID(context.Context) (int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oldestCalls++
	f.ops = append(f.ops, "oldest")
	return f.oldest, f.hasOldest, f.err
}

// HighestIssuedTransitionID mirrors store.DB's AUTOINCREMENT high-water mark: a
// fake with highest 0 models a table never written, which is a real 0 and not a
// missing read.
func (f *fakeTransitions) HighestIssuedTransitionID(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "highest")
	return f.highest, f.err
}

// ReplayFloor mirrors store.DB's durable prune floor: the highest id retention
// ever deleted. A fake with hasFloor false models a database nothing has been
// pruned from, so the handler's floor check is inert unless a test opts in.
func (f *fakeTransitions) ReplayFloor(context.Context) (int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.floorCalls++
	f.ops = append(f.ops, "floor")
	return f.floor, f.hasFloor, f.err
}

// setFloor changes the floor as a prune would: used from onReplay to commit a
// prune while the handler is inside its replay read. A prune records the floor
// row, so it also makes the floor present.
func (f *fakeTransitions) setFloor(floor int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.floor = floor
	f.hasFloor = true
}

// opLog returns a copy of the read order recorded so far.
func (f *fakeTransitions) opLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

func (f *fakeTransitions) calls() (oldest, replay int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.oldestCalls, f.replayCalls
}

func (f *fakeTransitions) floorReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.floorCalls
}

// sseFrame is one event from the stream, decoded far enough for a test to name
// its id, its event name and its payload. comment marks a heartbeat line.
type sseFrame struct {
	id      string
	event   string
	data    string
	comment bool
}

// readFrames decodes an SSE stream into frames. It runs until the body ends,
// which is what makes an assertion about a frame that never arrives fail on the
// test's own timeout rather than on the reader's.
func readFrames(body io.Reader) <-chan sseFrame {
	out := make(chan sseFrame, 64)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(body)
		var cur sseFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				out <- cur
				cur = sseFrame{}
			case strings.HasPrefix(line, ":"):
				cur.comment = true
			case strings.HasPrefix(line, "id: "):
				cur.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				cur.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	return out
}

// openEvents performs one SSE request and returns the live frame channel. The
// handler flushes its headers before entering its loop, so by the time this
// returns the subscription is in place and a publish cannot be missed.
func openEvents(t *testing.T, srv *Server, path string, header map[string]string) (*http.Response, <-chan sseFrame) {
	t.Helper()

	ts := httptest.NewServer(srv.Handler())
	ctx, cancel := context.WithCancel(context.Background())
	var resp *http.Response
	t.Cleanup(func() {
		cancel()
		if resp != nil {
			_ = resp.Body.Close()
		}
		ts.Close()
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Authorization") == "" {
		// The stream now goes through Handler, so it authenticates. The default
		// test authenticator (authz.AllowAll) accepts any token.
		req.Header.Set("Authorization", "Bearer dev")
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s = %d, want 200; body=%q", path, resp.StatusCode, body)
	}
	return resp, readFrames(resp.Body)
}

// nextFrame returns the next frame, whatever it is, or fails after a timeout.
func nextFrame(t *testing.T, frames <-chan sseFrame) sseFrame {
	t.Helper()
	select {
	case f, ok := <-frames:
		if !ok {
			t.Fatal("the event stream closed before the expected frame arrived")
		}
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an SSE frame")
	}
	return sseFrame{}
}

// nextEventFrame returns the next named event, skipping heartbeats.
func nextEventFrame(t *testing.T, frames <-chan sseFrame) sseFrame {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatal("the event stream closed before the expected event arrived")
			}
			if f.comment || f.event == "" {
				continue
			}
			return f
		case <-deadline:
			t.Fatal("timed out waiting for an SSE event frame")
		}
	}
}

// expectNoEventFrame asserts that nothing but heartbeats follows for within, so
// a frame the handler must not emit (a replayed row after a resync, or a row the
// client already had) fails the test instead of passing unnoticed.
func expectNoEventFrame(t *testing.T, frames <-chan sseFrame, within time.Duration) {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				return
			}
			if !f.comment && f.event != "" {
				t.Fatalf("unexpected extra frame: %+v", f)
			}
		case <-deadline:
			return
		}
	}
}

// transitionPayload decodes one transition frame's JSON payload.
func transitionPayload(t *testing.T, f sseFrame) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(f.data), &payload); err != nil {
		t.Fatalf("decode %s payload %q: %v", f.event, f.data, err)
	}
	return payload
}

// eventsServer builds an SSE server over the given bus and log.
func eventsServer(b *bus.Bus, tr TransitionReader, auth authz.Authorizer) *Server {
	if auth == nil {
		auth = allowAll{}
	}
	return New(Deps{
		Provider:   &fakeProvider{},
		Authorizer: auth, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{},
		Bus:         b,
		Transitions: tr,
		Log:         discardLogger(),
	})
}

// busSubscribers reports how many subscribers the bus currently holds. The bus
// exposes no count, and "the handler unsubscribed" is otherwise not observable
// from outside it; reading the map directly is a test-only seam, and it fails
// loudly if the field ever moves rather than silently passing.
//
// It is only safe on a bus that has stopped being mutated — either because no
// handler ever subscribed, or because the server has been closed and the
// handler that had subscribed has returned. Callers must establish that first;
// polling it while a handler is live is a data race on the map.
func busSubscribers(t *testing.T, b *bus.Bus) int {
	t.Helper()
	field := reflect.ValueOf(b).Elem().FieldByName("subs")
	if !field.IsValid() || field.Kind() != reflect.Map {
		t.Fatal("internal/bus changed shape: the subscriber-count test seam needs updating")
	}
	return field.Len()
}

var eventsBase = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

func transitionAt(id int64, at time.Time) model.Transition {
	return model.Transition{
		ID: id, ResourceKind: model.KindMonitor, ResourceID: "api",
		FromState: model.StateUp, ToState: model.StateDown,
		At: at, ConfigGeneration: 3, Cause: model.CauseCheck,
	}
}

func busEvent(id int64, at time.Time) bus.Event {
	return bus.Event{
		ID: id, Kind: model.KindMonitor, ResourceID: "api",
		From: model.StateUp, To: model.StateDown,
		At: at, Cause: model.CauseCheck,
	}
}

// TestEventsReplaysAfterLastEventID covers §10.3 replay: a client that
// reconnects with Last-Event-ID is served exactly the transitions above it, in
// id order, with the documented frame shape.
func TestEventsReplaysAfterLastEventID(t *testing.T) {
	b := bus.New()
	tr := &fakeTransitions{
		oldest: 1, hasOldest: true, highest: 3,
		replay: []model.Transition{
			transitionAt(2, eventsBase.Add(time.Second)),
			transitionAt(3, eventsBase.Add(2*time.Second)),
		},
	}
	srv := eventsServer(b, tr, nil)

	_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "1"})

	payloads := make([]map[string]any, 0, 2)
	for _, wantID := range []string{"2", "3"} {
		f := nextEventFrame(t, frames)
		if f.event != "transition" {
			t.Fatalf("event = %q, want transition", f.event)
		}
		if f.id != wantID {
			t.Errorf("id line = %q, want %q", f.id, wantID)
		}
		payload := transitionPayload(t, f)
		if got := fmt.Sprint(payload["id"]); got != wantID {
			t.Errorf("payload id = %s, want %s", got, wantID)
		}
		if got, want := payload["resource_kind"], "monitor"; got != want {
			t.Errorf("resource_kind = %v, want %v", got, want)
		}
		if got, want := payload["resource_id"], "api"; got != want {
			t.Errorf("resource_id = %v, want %v", got, want)
		}
		if got, want := payload["cause"], "check"; got != want {
			t.Errorf("cause = %v, want %v", got, want)
		}
		payloads = append(payloads, payload)
	}
	if got, want := payloads[1]["at"], "2026-10-19T12:00:02Z"; got != want {
		t.Errorf("at = %v, want %v (RFC 3339 UTC)", got, want)
	}
	// A backlog shorter than one page is read in a single call, and the page
	// size is the documented one.
	if _, replay := tr.calls(); replay != 1 {
		t.Errorf("TransitionsAfter calls = %d, want 1", replay)
	}
	tr.mu.Lock()
	limit := tr.replayLimit
	tr.mu.Unlock()
	if limit != replayBatch {
		t.Errorf("replay page size = %d, want %d", limit, replayBatch)
	}
}

// transitionLog builds a contiguous log of ids 1..n: the shape a real backlog
// has, so paging can be exercised without hand-writing every row.
func transitionLog(n int) []model.Transition {
	log := make([]model.Transition, 0, n)
	for id := 1; id <= n; id++ {
		log = append(log, transitionAt(int64(id), eventsBase.Add(time.Duration(id)*time.Second)))
	}
	return log
}

// TestEventsReplayPagesThroughLargeBacklog covers §10.3 replay past one page: a
// backlog larger than a single bounded read must still be replayed in full. One
// read would stop at the page boundary and leave the rest — rows that predate
// the live subscription and so are delivered by no other path — silently
// undelivered.
func TestEventsReplayPagesThroughLargeBacklog(t *testing.T) {
	const total = 2500
	b := bus.New()
	tr := &fakeTransitions{oldest: 1, hasOldest: true, highest: total, replay: transitionLog(total)}
	srv := eventsServer(b, tr, nil)

	_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "1"})

	// Every transition above the cursor, exactly once, in id order: a gap or a
	// duplicate shows up as an id that does not equal the next expected one.
	for id := int64(2); id <= total; id++ {
		f := nextEventFrame(t, frames)
		if f.event != "transition" {
			t.Fatalf("event = %q at id %d, want transition", f.event, id)
		}
		if f.id != strconv.FormatInt(id, 10) {
			t.Fatalf("id = %q, want %d (delivered once, in id order, no gap)", f.id, id)
		}
	}
	select {
	case f := <-frames:
		if !f.comment && f.event != "" {
			t.Fatalf("unexpected extra frame after the replayed backlog: %+v", f)
		}
	case <-time.After(50 * time.Millisecond):
	}
	if _, calls := tr.calls(); calls < 2 {
		t.Errorf("TransitionsAfter calls = %d, want more than one read (paging)", calls)
	}
}

// TestEventsReplayBeyondCapResyncsInsteadOfTruncating covers the §10.3 safety
// valve: a backlog larger than the cap is abandoned in favour of a snapshot,
// never truncated. A truncated replay looks complete to a client that cannot see
// the hole, so the rest of the backlog would never be delivered.
func TestEventsReplayBeyondCapResyncsInsteadOfTruncating(t *testing.T) {
	total := replayMaxRows + 1
	b := bus.New()
	tr := &fakeTransitions{oldest: 1, hasOldest: true, highest: int64(total), replay: transitionLog(total)}
	srv := eventsServer(b, tr, nil)

	_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "0"})

	f := nextEventFrame(t, frames)
	if f.event != "resync" {
		t.Fatalf("event = %q, want resync: an over-cap backlog must not be delivered partially", f.event)
	}
	if f.id != "" {
		t.Errorf("resync id line = %q, want none: it is not a position in the log", f.id)
	}
	var payload struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(f.data), &payload); err != nil {
		t.Fatalf("decode resync payload %q: %v", f.data, err)
	}
	if payload.Reason != reasonReplayUnavailable {
		t.Errorf("reason = %q, want %q", payload.Reason, reasonReplayUnavailable)
	}

	// No partial set precedes the live stream, and the cursor is preserved
	// across the resync: the next event is exactly the one published now.
	live := int64(total + 1)
	b.Publish(busEvent(live, eventsBase))
	if got := nextEventFrame(t, frames); got.id != strconv.FormatInt(live, 10) {
		t.Errorf("live id = %q, want %d after the resync", got.id, live)
	}
}

// TestReplayGapCapBoundary pins the off-by-one in the cap: a backlog of exactly
// max rows is still complete and therefore delivered, and only a backlog with a
// row to spare beyond max is abandoned. A truncated replay is the failure this
// boundary decides.
func TestReplayGapCapBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		n        int
		resync   bool
		wantRows int
	}{
		{"under the cap", 5, false, 5},
		{"exactly the cap", 6, false, 6},
		{"over the cap", 7, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &fakeTransitions{replay: transitionLog(tc.n)}
			rows, resync, err := replayGap(context.Background(), tr, 0, 3, 6)
			if err != nil {
				t.Fatalf("replayGap: %v", err)
			}
			if resync != tc.resync {
				t.Errorf("resync = %v, want %v", resync, tc.resync)
			}
			if len(rows) != tc.wantRows {
				t.Fatalf("rows = %d, want %d", len(rows), tc.wantRows)
			}
			for i, row := range rows {
				if want := int64(i + 1); row.ID != want {
					t.Errorf("rows[%d].ID = %d, want %d (id order)", i, row.ID, want)
				}
			}
		})
	}
}

// TestEventsLastEventIDQueryParam covers the second cursor spelling: a client
// that cannot set a header may pass last_event_id instead, and it means the
// same thing.
func TestEventsLastEventIDQueryParam(t *testing.T) {
	b := bus.New()
	tr := &fakeTransitions{oldest: 1, hasOldest: true, highest: 2, replay: []model.Transition{transitionAt(2, eventsBase)}}
	srv := eventsServer(b, tr, nil)

	_, frames := openEvents(t, srv, "/api/v1/events?last_event_id=1", nil)
	if f := nextEventFrame(t, frames); f.id != "2" {
		t.Errorf("id = %q, want 2", f.id)
	}
}

// TestEventsDeliversLiveEventsExactlyOnce covers §10.3's ordering rule: the bus
// is subscribed before the replay is read, so an event committed inside that
// window arrives on both paths — and must be delivered to the client once, in
// id order. A duplicate here is a client applying a transition twice; a gap is
// a client never hearing about it.
func TestEventsDeliversLiveEventsExactlyOnce(t *testing.T) {
	b := bus.New()
	tr := &fakeTransitions{
		oldest: 1, hasOldest: true, highest: 3,
		replay: []model.Transition{transitionAt(2, eventsBase), transitionAt(3, eventsBase)},
	}
	tr.onReplay = func() {
		// Committed between the subscription and the replay read: 3 is already
		// in the replay, 4 is newer than anything replayed.
		b.Publish(busEvent(3, eventsBase))
		b.Publish(busEvent(4, eventsBase))
	}
	srv := eventsServer(b, tr, nil)

	_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "1"})

	seen := make([]string, 0, 4)
	for len(seen) < 3 {
		seen = append(seen, nextEventFrame(t, frames).id)
	}
	if got, want := strings.Join(seen, ","), "2,3,4"; got != want {
		t.Fatalf("transition ids = %s, want %s (exactly once, in order)", got, want)
	}
	// Nothing else may follow: a duplicate 3 or 4 would appear here.
	select {
	case f := <-frames:
		if !f.comment && f.event != "" {
			t.Fatalf("unexpected extra frame after the deduplicated stream: %+v", f)
		}
	case <-time.After(50 * time.Millisecond):
	}
}

// TestEventsWithoutLastEventIDIsLiveOnly covers §10.3's first connection: with
// no cursor there is nothing to replay, so the handler must not read the log at
// all and simply streams what happens next.
func TestEventsWithoutLastEventIDIsLiveOnly(t *testing.T) {
	b := bus.New()
	tr := &fakeTransitions{oldest: 1, hasOldest: true, replay: []model.Transition{transitionAt(2, eventsBase)}}
	srv := eventsServer(b, tr, nil)

	_, frames := openEvents(t, srv, "/api/v1/events", nil)

	// The subscription exists once the headers are flushed, so this cannot race.
	b.Publish(busEvent(7, eventsBase))
	b.Publish(busEvent(8, eventsBase))

	for _, want := range []string{"7", "8"} {
		if f := nextEventFrame(t, frames); f.id != want {
			t.Errorf("id = %q, want %q", f.id, want)
		}
	}
	if oldest, replay := tr.calls(); oldest != 0 || replay != 0 {
		t.Errorf("log reads = (%d, %d), want none without a Last-Event-ID", oldest, replay)
	}
}

// TestEventsResyncWhenReplayIsUnavailable covers §10.3's recovery path:
// retention has removed the events the client asked for, so the server says so
// and continues live — the client refetches the snapshot rather than sitting on
// a stream with a hole it cannot see.
func TestEventsResyncWhenReplayIsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		tr                     *fakeTransitions
		lastID                 string
		wantOldest, wantReplay int
	}{
		{
			name:   "retention moved past the cursor",
			tr:     &fakeTransitions{oldest: 100, hasOldest: true, highest: 100},
			lastID: "5", wantOldest: 1, wantReplay: 0,
		},
		{
			name:   "the log is empty and the client had a position",
			tr:     &fakeTransitions{highest: 5},
			lastID: "5", wantOldest: 1, wantReplay: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bus.New()
			srv := eventsServer(b, tc.tr, nil)

			_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": tc.lastID})

			f := nextEventFrame(t, frames)
			if f.event != "resync" {
				t.Fatalf("event = %q, want resync", f.event)
			}
			if f.id != "" {
				t.Errorf("resync id line = %q, want none: it is not a position in the log", f.id)
			}
			var payload struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal([]byte(f.data), &payload); err != nil {
				t.Fatalf("decode resync payload %q: %v", f.data, err)
			}
			if payload.Reason != "replay_unavailable" {
				t.Errorf("reason = %q, want replay_unavailable", payload.Reason)
			}

			// The stream continues live.
			b.Publish(busEvent(101, eventsBase))
			if live := nextEventFrame(t, frames); live.id != "101" {
				t.Errorf("live id = %q, want 101", live.id)
			}

			oldest, replay := tc.tr.calls()
			if oldest != tc.wantOldest || replay != tc.wantReplay {
				t.Errorf("log reads = (%d, %d), want (%d, %d)", oldest, replay, tc.wantOldest, tc.wantReplay)
			}
		})
	}
}

// TestEventsResyncOnPrunedInteriorID covers the anchor-created hole: retention
// keeps one anchor per resource, so pruning [1,2,3,4] can leave [1,3,4] with 2
// deleted. MIN(id) is still 1, so the oldest-gap check cannot see it; the durable
// replay floor (2) is what stops a client resuming from 1 being silently served
// 3 and 4 with event 2 missing forever.
//
// The boundary is exact: a cursor below the floor resyncs, a cursor at the floor
// replays (the floor id itself was deleted but the client says it has seen it,
// and every id above the floor is retained), and a cursor above it replays only
// the newer rows. A `<=` instead of `<` in the handler would turn the middle case
// into a resync, which is the mistake these cases guard.
func TestEventsResyncOnPrunedInteriorID(t *testing.T) {
	// The same sparse log the store produces after a prune: 1 and 3 are anchors,
	// 2 is gone, 4 is retained.
	sparse := func() *fakeTransitions {
		return &fakeTransitions{
			oldest: 1, hasOldest: true, highest: 4, floor: 2, hasFloor: true,
			replay: []model.Transition{
				transitionAt(3, eventsBase.Add(2*time.Second)),
				transitionAt(4, eventsBase.Add(3*time.Second)),
			},
		}
	}

	t.Run("cursor below the floor resyncs instead of skipping the hole", func(t *testing.T) {
		b := bus.New()
		tr := sparse()
		srv := eventsServer(b, tr, nil)

		_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "1"})

		f := nextEventFrame(t, frames)
		if f.event != "resync" {
			t.Fatalf("event = %q, want resync: id 2 was pruned and cannot be replayed", f.event)
		}
		if f.id != "" {
			t.Errorf("resync id line = %q, want none", f.id)
		}
		var payload struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(f.data), &payload); err != nil {
			t.Fatalf("decode resync payload %q: %v", f.data, err)
		}
		if payload.Reason != reasonReplayUnavailable {
			t.Errorf("reason = %q, want %q", payload.Reason, reasonReplayUnavailable)
		}

		// No transition of the sparse backlog is delivered: the next event frame
		// is a live one, never 3 or 4 replayed as if the log were contiguous.
		b.Publish(busEvent(5, eventsBase.Add(4*time.Second)))
		if live := nextEventFrame(t, frames); live.id != "5" {
			t.Errorf("next event id = %q, want 5 (live only; the backlog must not be replayed)", live.id)
		}
		// The replay is read before the floor now, but a floor resync discards
		// it, so the pages never become frames.
		if _, replay := tr.calls(); replay != 1 {
			t.Errorf("TransitionsAfter calls = %d, want 1 (the replay is read, then abandoned)", replay)
		}
		if reads := tr.floorReads(); reads != 1 {
			t.Errorf("ReplayFloor calls = %d, want 1", reads)
		}
	})

	t.Run("cursor exactly at the floor replays every retained id above it", func(t *testing.T) {
		b := bus.New()
		tr := sparse()
		srv := eventsServer(b, tr, nil)

		// Cursor 2 is the floor: id 2 is gone, but the client claims to have seen
		// it, and 3 and 4 are retained, so this is a complete replay, not a hole.
		_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "2"})

		for _, wantID := range []string{"3", "4"} {
			f := nextEventFrame(t, frames)
			if f.event != transitionEvent || f.id != wantID {
				t.Fatalf("frame = {event:%q id:%q}, want transition %s: a cursor at the floor is replayable", f.event, f.id, wantID)
			}
		}
		expectNoEventFrame(t, frames, 50*time.Millisecond)
		if _, replay := tr.calls(); replay != 1 {
			t.Errorf("TransitionsAfter calls = %d, want 1", replay)
		}
	})

	t.Run("cursor above the floor replays only newer ids", func(t *testing.T) {
		b := bus.New()
		tr := sparse()
		srv := eventsServer(b, tr, nil)

		_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "3"})

		f := nextEventFrame(t, frames)
		if f.event != transitionEvent || f.id != "4" {
			t.Fatalf("frame = {event:%q id:%q}, want transition 4: only ids above the cursor are replayed", f.event, f.id)
		}
		expectNoEventFrame(t, frames, 50*time.Millisecond)
		if _, replay := tr.calls(); replay != 1 {
			t.Errorf("TransitionsAfter calls = %d, want 1", replay)
		}
	})
}

// TestEventsEmptyLogFloorBoundary covers the pruned-empty log: retention has
// removed every row but the durable floor remains (an upgraded database seeds it
// from the AUTOINCREMENT high-water mark). Whether a resuming client lost
// anything is decided by the late floor read, not by `found` alone. A cursor at
// or above the floor has seen every event ever issued, so resyncing it would
// make it refetch the snapshot on every reconnect until a new event appears. A
// cursor below the floor may have missed pruned events, including all of them.
// Without a floor row the handler keeps the conservative no-row behaviour.
func TestEventsEmptyLogFloorBoundary(t *testing.T) {
	for _, tc := range []struct {
		name          string
		floor         int64
		hasFloor      bool
		highest       int64
		lastID        string
		wantResync    bool
		wantFloorRead bool
	}{
		{"cursor at the floor has seen everything", 6, true, 6, "6", false, true},
		{"cursor above the floor has seen everything", 6, true, 9, "9", false, true},
		{"cursor below the floor may have missed pruned events", 6, true, 6, "5", true, true},
		{"cursor zero below the floor is a first-time client", 6, true, 6, "0", false, true},
		{"no floor row stays conservative", 0, false, 6, "5", true, true},
		// Above the highest issued id even though it is also above the floor:
		// the head, not the floor, is what names events this server never had.
		{"cursor above the highest issued id resyncs", 6, true, 9, "10", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bus.New()
			// An empty table: no retained rows, so there is no replay. The floor
			// and the highest issued id are the only inputs that can decide the
			// stream may be incomplete.
			tr := &fakeTransitions{highest: tc.highest, floor: tc.floor, hasFloor: tc.hasFloor}
			srv := eventsServer(b, tr, nil)

			_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": tc.lastID})

			// Published after the headers: the stream is live either way, so a
			// resync, if any, is the frame before this event. The id is above
			// every cursor in the table so the live dedup never swallows it.
			b.Publish(busEvent(100, eventsBase))
			f := nextEventFrame(t, frames)
			if tc.wantResync {
				if f.event != resyncEvent {
					t.Fatalf("first frame = {event:%q id:%q}, want resync: cursor %s lost events (floor %d, highest %d)", f.event, f.id, tc.lastID, tc.floor, tc.highest)
				}
				if live := nextEventFrame(t, frames); live.event != transitionEvent || live.id != "100" {
					t.Fatalf("frame after resync = {event:%q id:%q}, want live transition 100", live.event, live.id)
				}
			} else if f.event != transitionEvent || f.id != "100" {
				t.Fatalf("first frame = {event:%q id:%q}, want live transition 100: cursor %s must not resync", f.event, f.id, tc.lastID)
			}
			wantFloorReads := 0
			if tc.wantFloorRead {
				wantFloorReads = 1
			}
			if reads := tr.floorReads(); reads != wantFloorReads {
				t.Errorf("ReplayFloor calls = %d, want %d: the empty-table decision needs the floor only when the cursor is within the log", reads, wantFloorReads)
			}
		})
	}
}

// TestEventsCursorBoundary covers the cursor's upper edge. A cursor above the
// highest id ever issued names events this database does not have — the state
// left by restoring an older backup — so the handler must resync once, replay
// nothing, and continue from the head: the ids issued after the restore are all
// above the head and must still be delivered. The comparison is `lastID >
// highest` with no addition on the cursor, so math.MaxInt64 resyncs once
// instead of wrapping negative; a cursor exactly at the head does not resync.
func TestEventsCursorBoundary(t *testing.T) {
	t.Run("cursor above the head resyncs, replays nothing, and continues from the head", func(t *testing.T) {
		b := bus.New()
		// Log rows 1..3; the client says it has seen up to 10, which this server
		// never issued.
		tr := &fakeTransitions{
			oldest: 1, hasOldest: true, highest: 3,
			replay: transitionLog(3),
		}
		srv := eventsServer(b, tr, nil)

		_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "10"})

		f := nextEventFrame(t, frames)
		if f.event != resyncEvent {
			t.Fatalf("event = %q, want resync: the cursor is above every issued id", f.event)
		}
		if f.id != "" {
			t.Errorf("resync id line = %q, want none: it is not a position in the log", f.id)
		}
		var payload struct {
			Reason      string `json:"reason"`
			ResetCursor bool   `json:"reset_cursor"`
		}
		if err := json.Unmarshal([]byte(f.data), &payload); err != nil {
			t.Fatalf("decode resync payload %q: %v", f.data, err)
		}
		if payload.Reason != reasonReplayUnavailable {
			t.Errorf("reason = %q, want %q", payload.Reason, reasonReplayUnavailable)
		}
		if !payload.ResetCursor {
			t.Errorf("resync %s leaves the client deduplicating against id 10", f.data)
		}
		// No replay row may follow: 1..3 are below the cursor and the client
		// refetches the snapshot instead.
		expectNoEventFrame(t, frames, 50*time.Millisecond)
		if _, replay := tr.calls(); replay != 0 {
			t.Errorf("TransitionsAfter calls = %d, want 0: nothing can fill a cursor above the head", replay)
		}

		// The stream continues from the head, so the first id issued after the
		// restore is delivered rather than skipped by the stale cursor.
		b.Publish(busEvent(4, eventsBase))
		if live := nextEventFrame(t, frames); live.id != "4" {
			t.Errorf("live id = %q, want 4: the stream must continue from the server sequence, not the client cursor", live.id)
		}
	})

	t.Run("empty pruned log resyncs an above-head cursor and delivers the next id", func(t *testing.T) {
		b := bus.New()
		// No rows survive and the floor sits below the cursor, so only the
		// highest issued id can identify this as a restore.
		tr := &fakeTransitions{highest: 3, floor: 3, hasFloor: true}
		srv := eventsServer(b, tr, nil)

		_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "10"})

		if f := nextEventFrame(t, frames); f.event != resyncEvent {
			t.Fatalf("event = %q, want resync: the cursor is above the highest issued id", f.event)
		}
		b.Publish(busEvent(4, eventsBase))
		if live := nextEventFrame(t, frames); live.id != "4" {
			t.Errorf("live id = %q, want 4", live.id)
		}
		if reads := tr.floorReads(); reads != 0 {
			t.Errorf("ReplayFloor calls = %d, want 0: the head decides before the floor is needed", reads)
		}
	})

	t.Run("cursor at the highest issued id does not resync", func(t *testing.T) {
		b := bus.New()
		tr := &fakeTransitions{oldest: 1, hasOldest: true, highest: 6, floor: 6, hasFloor: true}
		srv := eventsServer(b, tr, nil)

		_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{
			"Last-Event-ID": "6",
		})

		// No replay and no resync: the stream must simply stay open and quiet.
		expectNoEventFrame(t, frames, 100*time.Millisecond)
		if _, replay := tr.calls(); replay != 1 {
			t.Errorf("TransitionsAfter calls = %d, want 1 (a cursor at the head reads an empty page)", replay)
		}
	})

	t.Run("max int64 cursor resyncs once without overflowing", func(t *testing.T) {
		b := bus.New()
		tr := &fakeTransitions{oldest: 1, hasOldest: true, highest: 6, floor: 6, hasFloor: true}
		srv := eventsServer(b, tr, nil)

		_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{
			"Last-Event-ID": strconv.FormatInt(math.MaxInt64, 10),
		})

		// `lastID > highest` needs no addition, so the furthest-ahead cursor a
		// client can send is classified, not wrapped: exactly one resync.
		if f := nextEventFrame(t, frames); f.event != resyncEvent {
			t.Fatalf("event = %q, want resync: max int64 is above the head", f.event)
		}
		expectNoEventFrame(t, frames, 50*time.Millisecond)
		if _, replay := tr.calls(); replay != 0 {
			t.Errorf("TransitionsAfter calls = %d, want 0", replay)
		}
	})

	t.Run("cursor below the oldest retained id resyncs", func(t *testing.T) {
		b := bus.New()
		tr := &fakeTransitions{oldest: 100, hasOldest: true, highest: 100}
		srv := eventsServer(b, tr, nil)

		_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "5"})

		f := nextEventFrame(t, frames)
		if f.event != resyncEvent {
			t.Fatalf("event = %q, want resync: ids 6..99 are gone", f.event)
		}
		if strings.Contains(f.data, "reset_cursor") {
			t.Errorf("a retention gap must keep the client's cursor: %s", f.data)
		}
		if _, replay := tr.calls(); replay != 0 {
			t.Errorf("TransitionsAfter calls = %d, want 0: the gap is decided without a replay read", replay)
		}
	})
}

// TestEventsResyncWhenPruneCommitsDuringReplay is the regression for the window
// between the replay read and the floor read. Oldest is read before the replay
// and the floor only after it; a prune that commits while the replay pages are
// being read is therefore seen by the late floor read and forces resync. With
// the old order (floor before the replay) that commit would land after the floor
// read: the replay would omit the deleted ids while the stale floor did not
// resync, and the client would silently skip events that existed when it
// connected.
//
// The fake raises its floor from 2 to 6 inside the first replay read, modelling
// exactly that commit. The handler must notice on its post-replay floor read and
// send resync with none of the replayed rows. Both first-prune (no floor
// recorded) and later-prune (floor already at 2) states are covered.
func TestEventsResyncWhenPruneCommitsDuringReplay(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hasFloor bool
	}{
		{"no floor recorded before the prune", false},
		{"floor already recorded before the prune", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bus.New()
			tr := &fakeTransitions{
				oldest: 1, hasOldest: true, highest: 7, floor: 2, hasFloor: tc.hasFloor,
				replay: []model.Transition{
					transitionAt(1, eventsBase.Add(time.Second)),
					transitionAt(3, eventsBase.Add(2*time.Second)),
					transitionAt(4, eventsBase.Add(3*time.Second)),
					transitionAt(7, eventsBase.Add(4*time.Second)),
				},
			}
			tr.onReplay = func() {
				// A prune commits while the handler is inside its replay read:
				// 5 and 6 are deleted, so the floor rises to 6 — above the
				// client's cursor.
				tr.setFloor(6)
			}
			srv := eventsServer(b, tr, nil)

			_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "1"})

			f := nextEventFrame(t, frames)
			if f.event != resyncEvent {
				t.Fatalf("event = %q, want resync: the prune committed during the replay must be seen by the late floor read", f.event)
			}
			// The replay was abandoned, so the next event is the live one — never
			// 3, 4 or 7 replayed past the hole.
			b.Publish(busEvent(8, eventsBase.Add(5*time.Second)))
			if live := nextEventFrame(t, frames); live.id != "8" {
				t.Errorf("next event id = %q, want 8: a floor resync must emit zero replay frames (got a backlog row)", live.id)
			}

			// The read order is the fix: the floor must be read after the pages,
			// which is what lets it observe the prune.
			ops := tr.opLog()
			replayAt, floorAt := -1, -1
			for i, op := range ops {
				switch op {
				case "replay":
					replayAt = i
				case "floor":
					floorAt = i
				}
			}
			if replayAt < 0 || floorAt < 0 {
				t.Fatalf("read order = %v, want both a replay and a floor read", ops)
			}
			if floorAt < replayAt {
				t.Errorf("read order = %v, want the floor read after the replay read", ops)
			}
		})
	}
}

// TestEventsResyncOnPrunedInteriorIDEndToEnd runs real retention and the real
// SSE handler over one store: pruning leaves [1,3,4] with id 2 deleted, a cursor
// of 1 is resynced instead of replayed past the hole, and a cursor at the floor
// replays exactly. It also pins store.DB as the production TransitionReader, so
// the interface and the store cannot drift apart unnoticed.
func TestEventsResyncOnPrunedInteriorIDEndToEnd(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "risu.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	base := time.Date(2026, 10, 20, 6, 0, 0, 0, time.UTC)
	apply := func(resourceID string, at time.Time) {
		t.Helper()
		if _, err := db.ApplyTransition(ctx, model.Transition{
			ResourceKind: model.KindMonitor, ResourceID: resourceID,
			FromState: model.StateUp, ToState: model.StateDown,
			At: at, Cause: model.CauseCheck,
		}); err != nil {
			t.Fatalf("apply transition for %s at %s: %v", resourceID, at, err)
		}
	}
	apply("a", base.Add(-3*time.Hour)) // id 1: a's anchor
	apply("b", base.Add(-4*time.Hour)) // id 2: deleted interior event
	apply("b", base.Add(-2*time.Hour)) // id 3: b's anchor
	apply("a", base.Add(time.Hour))    // id 4: fresh

	if _, err := db.Prune(ctx, store.PrunePolicy{TransitionsBefore: base}); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	floor, found, err := db.ReplayFloor(ctx)
	if err != nil {
		t.Fatalf("ReplayFloor: %v", err)
	}
	if !found || floor != 2 {
		t.Fatalf("ReplayFloor = (%d, %v), want (2, true)", floor, found)
	}

	srv := New(Deps{
		Provider:   &fakeProvider{},
		Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{},
		Bus: bus.New(), Transitions: db, Log: discardLogger(),
	})

	_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "1"})
	if f := nextEventFrame(t, frames); f.event != resyncEvent {
		t.Fatalf("event = %q, want resync: the cursor sits below the pruned floor", f.event)
	}

	_, frames = openEvents(t, srv, "/api/v1/events", map[string]string{"Last-Event-ID": "3"})
	f := nextEventFrame(t, frames)
	if f.event != transitionEvent || f.id != "4" {
		t.Fatalf("frame = {event:%q id:%q}, want transition 4: a cursor at the floor replays", f.event, f.id)
	}
}

// TestEventsHeartbeat covers §10.3's keepalive: an idle connection emits a
// comment frame on the configured interval so a proxy does not reap it. The
// interval is injected, so the test asserts the frame without waiting 15s.
func TestEventsHeartbeat(t *testing.T) {
	b := bus.New()
	srv := eventsServer(b, &fakeTransitions{}, nil)
	srv.heartbeat = 5 * time.Millisecond

	_, frames := openEvents(t, srv, "/api/v1/events", nil)

	f := nextFrame(t, frames)
	if !f.comment {
		t.Fatalf("frame = %+v, want a heartbeat comment", f)
	}
	if f.event != "" || f.data != "" || f.id != "" {
		t.Errorf("heartbeat frame = %+v, want a bare comment line", f)
	}
}

// deadlineSSERecord is one write or flush observed by deadlineSSEWriter, with
// the deadline in force at that call and the number of deadline arms issued so
// far. A record whose arms count did not rise since the previous one is a
// write or flush that skipped its deadline (§4.4: a wedged peer cannot be
// allowed to pin the stream forever).
type deadlineSSERecord struct {
	kind     string
	payload  string
	arms     int
	deadline time.Time
}

// deadlineSSEWriter is an http.ResponseWriter + http.Flusher that carries a
// write deadline, records every write and flush, and reports them on a channel.
// A bare httptest.ResponseRecorder cannot carry a deadline (the controller
// reports ErrNotSupported), and its body is not safe to poll while the handler
// writes, so this double also serializes all observation.
type deadlineSSEWriter struct {
	mu      sync.Mutex
	header  http.Header
	status  int
	body    bytes.Buffer
	current time.Time
	arms    int
	records chan deadlineSSERecord
}

func newDeadlineSSEWriter() *deadlineSSEWriter {
	return &deadlineSSEWriter{
		header:  make(http.Header),
		records: make(chan deadlineSSERecord, 1024),
	}
}

func (w *deadlineSSEWriter) Header() http.Header { return w.header }

func (w *deadlineSSEWriter) WriteHeader(status int) {
	w.mu.Lock()
	w.status = status
	w.mu.Unlock()
}

func (w *deadlineSSEWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.current = t
	w.arms++
	return nil
}

func (w *deadlineSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.body.Write(p)
	w.records <- deadlineSSERecord{kind: "write", payload: string(p), arms: w.arms, deadline: w.current}
	return n, err
}

func (w *deadlineSSEWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.records <- deadlineSSERecord{kind: "flush", arms: w.arms, deadline: w.current}
}

// lastDeadline returns the most recently set write deadline. A zero value is a
// clear, which is what the handler must leave behind when it exits.
func (w *deadlineSSEWriter) lastDeadline() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.current
}

// TestEventsWritesCarryDeadline covers the SSE write bound (§4.4): every write
// and every flush, from the replay through the heartbeat to a live frame and its
// flush, arms a non-zero write deadline; the handler clears it on exit so a
// later request on the same keep-alive connection is not charged an old
// connection's budget.
//
// The assertions are per call, not per handler: each recorded write/flush must
// have raised the arm count since the previous record, which fails if a single
// write or flush skipped its arm. No real timeout is waited for.
func TestEventsWritesCarryDeadline(t *testing.T) {
	b := bus.New()
	tr := &fakeTransitions{
		oldest: 1, hasOldest: true, highest: 2,
		replay: []model.Transition{transitionAt(2, eventsBase.Add(time.Second))},
	}
	srv := eventsServer(b, tr, nil)
	srv.heartbeat = 5 * time.Millisecond

	w := newDeadlineSSEWriter()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the SSE handler did not return after cancellation")
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	req.Header.Set("Last-Event-ID", "1")
	// Principal present so the heartbeat revalidation keeps the stream open.
	req = req.WithContext(authz.WithPrincipal(ctx, authz.Principal{}))
	go func() {
		defer close(done)
		srv.handleEvents(w, req)
	}()

	var (
		sawReplay, sawHeartbeat, sawLive, sawLiveFlush bool
		awaitingLiveFlush                              bool
		prevArms                                       int
		published                                      bool
	)
	deadline := time.After(5 * time.Second)
	for !(sawReplay && sawHeartbeat && sawLive && sawLiveFlush) {
		select {
		case rec := <-w.records:
			if rec.arms <= prevArms {
				t.Fatalf("%s %q did not arm a write deadline (arms %d, previous %d)",
					rec.kind, rec.payload, rec.arms, prevArms)
			}
			if rec.deadline.IsZero() {
				t.Fatalf("%s %q ran with a cleared write deadline", rec.kind, rec.payload)
			}
			prevArms = rec.arms
			if awaitingLiveFlush {
				// The handler flushes immediately after the live frame, so the
				// next record must be that flush; stopping at the write would
				// leave the flush unproven.
				if rec.kind != "flush" {
					t.Fatalf("record after the live frame = %q, want the frame's flush", rec.kind)
				}
				awaitingLiveFlush = false
				sawLiveFlush = true
				continue
			}
			if rec.kind != "write" {
				continue
			}
			switch {
			case strings.Contains(rec.payload, "id: 2\n"):
				sawReplay = true
			case strings.Contains(rec.payload, ": heartbeat"):
				sawHeartbeat = true
			case strings.Contains(rec.payload, "id: 3\n"):
				sawLive = true
				awaitingLiveFlush = true
			}
			if sawReplay && !published {
				// The replay cursor is now 2, so 3 is delivered live.
				b.Publish(busEvent(3, eventsBase.Add(2*time.Second)))
				published = true
			}
		case <-deadline:
			t.Fatalf("timed out observing phases: replay=%v heartbeat=%v live=%v live-flush=%v",
				sawReplay, sawHeartbeat, sawLive, sawLiveFlush)
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the SSE handler did not return after cancellation")
	}
	if got := w.lastDeadline(); !got.IsZero() {
		t.Errorf("write deadline after handler exit = %v, want cleared (zero)", got)
	}
}

// TestEventsResyncFlushCarriesDeadline covers the resync path's flush as well as
// its write. The drop is committed in the afterSubscribe window — the smallest
// deterministic trigger available to this harness: the subscriber's buffer
// overflows before the handler observes the baseline, so its own drop counter
// rises and the handler answers writeResync followed by a flush (the same two
// calls the pre-loop replay-unavailable resync makes). The recording writer
// waits for that flush rather than stopping at the write, and the arm-count
// assertion fails if either call skipped its deadline.
func TestEventsResyncFlushCarriesDeadline(t *testing.T) {
	b := bus.New()
	srv := eventsServer(b, &fakeTransitions{}, nil)
	srv.heartbeat = 10 * time.Millisecond

	// subscriberBuffer is 64 in internal/bus; publishing well past it guarantees
	// drop, which is what makes the handler emit a resync.
	srv.afterSubscribe = func() {
		for i := int64(1); i <= 200; i++ {
			b.Publish(busEvent(i, eventsBase))
		}
	}

	w := newDeadlineSSEWriter()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the SSE handler did not return after cancellation")
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	req = req.WithContext(authz.WithPrincipal(ctx, authz.Principal{}))
	go func() {
		defer close(done)
		srv.handleEvents(w, req)
	}()

	var (
		sawResyncWrite, sawResyncFlush bool
		awaitingResyncFlush            bool
		prevArms                       int
	)
	deadline := time.After(5 * time.Second)
	for !(sawResyncWrite && sawResyncFlush) {
		select {
		case rec := <-w.records:
			if rec.arms <= prevArms {
				t.Fatalf("%s %q did not arm a write deadline (arms %d, previous %d)",
					rec.kind, rec.payload, rec.arms, prevArms)
			}
			if rec.deadline.IsZero() {
				t.Fatalf("%s %q ran with a cleared write deadline", rec.kind, rec.payload)
			}
			prevArms = rec.arms
			if awaitingResyncFlush {
				if rec.kind != "flush" {
					t.Fatalf("record after the resync frame = %q, want the frame's flush", rec.kind)
				}
				awaitingResyncFlush = false
				sawResyncFlush = true
				continue
			}
			if rec.kind == "write" && strings.Contains(rec.payload, "event: "+resyncEvent+"\n") {
				sawResyncWrite = true
				awaitingResyncFlush = true
			}
		case <-deadline:
			t.Fatalf("timed out observing a resync: write=%v flush=%v",
				sawResyncWrite, sawResyncFlush)
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the SSE handler did not return after cancellation")
	}
	if got := w.lastDeadline(); !got.IsZero() {
		t.Errorf("write deadline after handler exit = %v, want cleared (zero)", got)
	}
}

// TestEventsDisconnectUnsubscribes covers §10.3's connection cleanup: when the
// client goes away the handler returns and releases its bus subscription, so a
// long-lived daemon does not accumulate subscribers for dead connections.
//
// The subscription is proved behaviourally (a published event arrives), and the
// count is read only after the server has closed, which is what guarantees the
// handler goroutine has returned and the bus is no longer being mutated.
func TestEventsDisconnectUnsubscribes(t *testing.T) {
	b := bus.New()
	srv := eventsServer(b, &fakeTransitions{}, nil)

	ts := httptest.NewServer(srv.Router())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	frames := readFrames(resp.Body)

	// Delivered live, so the handler is subscribed and draining: the count read
	// below is not vacuous.
	b.Publish(busEvent(1, eventsBase))
	if f := nextEventFrame(t, frames); f.id != "1" {
		t.Fatalf("id = %q, want 1: the handler was not streaming", f.id)
	}

	cancel()
	_ = resp.Body.Close()
	closed := make(chan struct{})
	go func() {
		ts.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the SSE handler did not return after the client disconnected")
	}

	if n := busSubscribers(t, b); n != 0 {
		t.Errorf("bus subscribers = %d, want 0 after the client disconnected", n)
	}
}

// TestEventsBusDropSendsResync covers the bus's drop signal: the bus counts
// every event it could not deliver, and a rise while this connection is
// streaming means it may have missed one, so the client is told to refetch the
// snapshot (§10.3).
func TestEventsBusDropSendsResync(t *testing.T) {
	b := bus.New()
	srv := eventsServer(b, &fakeTransitions{}, nil)

	_, frames := openEvents(t, srv, "/api/v1/events", nil)

	// A subscriber that never drains: its buffer fills, and every further
	// publish is counted as dropped by the bus.
	_, _, unsubscribe := b.Subscribe()
	defer unsubscribe()
	for i := int64(1); i <= 200; i++ {
		b.Publish(busEvent(i, eventsBase))
	}
	if b.Dropped() == 0 {
		t.Fatal("the bus counted no drops, so the test cannot exercise the resync path")
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatal("the event stream closed before a resync frame arrived")
			}
			if f.event == "resync" {
				return
			}
		case <-deadline:
			t.Fatal("no resync frame after the bus dropped events")
		}
	}
}

// TestEventsDropBeforeBaselineResyncs covers the subscribe-to-baseline window.
// The subscriber's own counter starts at zero when Subscribe creates it, so a
// drop that lands between Subscribe and the first observation must be compared
// against zero, not absorbed by a baseline read taken after the drop. The
// afterSubscribe seam fills this connection's buffer inside exactly that window;
// a baseline read there would swallow the whole gap and the client would never
// be told to refetch the snapshot (§10.3).
func TestEventsDropBeforeBaselineResyncs(t *testing.T) {
	b := bus.New()
	srv := eventsServer(b, &fakeTransitions{}, nil)
	srv.heartbeat = 10 * time.Millisecond

	// subscriberBuffer is 64 in internal/bus; publishing well past it guarantees
	// the handler's own subscription drops events it can no longer receive.
	const published = 200
	srv.afterSubscribe = func() {
		for i := int64(1); i <= published; i++ {
			b.Publish(busEvent(i, eventsBase))
		}
	}

	_, frames := openEvents(t, srv, "/api/v1/events", nil)

	deadline := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatal("the event stream closed before a resync frame arrived")
			}
			if f.event == resyncEvent {
				return
			}
		case <-deadline:
			t.Fatal("no resync frame after a drop inside the subscribe-to-baseline window")
		}
	}
}

// TestDropGapDetectsWrap pins the resync comparison. The drop counter is a
// signed int64, so `next > baseline` misses a counter that wrapped and became
// numerically smaller; `!=` is the correct "the counter moved" test.
func TestDropGapDetectsWrap(t *testing.T) {
	tests := []struct {
		name     string
		next     int64
		baseline int64
		want     bool
	}{
		{name: "unchanged", next: 0, baseline: 0, want: false},
		{name: "one drop", next: 1, baseline: 0, want: true},
		{name: "more drops", next: 7, baseline: 3, want: true},
		{name: "signed wrap", next: math.MinInt64, baseline: math.MaxInt64, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := dropGap(tt.next, tt.baseline); got != tt.want {
				t.Errorf("dropGap(%d, %d) = %v, want %v", tt.next, tt.baseline, got, tt.want)
			}
		})
	}
}

// TestEventsInvalidCursorIsRejected covers the bounded 400: a Last-Event-ID that
// is not a transition id is answerable, and treating it as absent would quietly
// skip the events the client believes it holds.
func TestEventsInvalidCursorIsRejected(t *testing.T) {
	for _, raw := range []string{"abc", "-1", "1.5"} {
		t.Run(raw, func(t *testing.T) {
			b := bus.New()
			srv := eventsServer(b, &fakeTransitions{}, nil)

			ts := httptest.NewServer(srv.Router())
			defer ts.Close()

			req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/events", nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.Header.Set("Last-Event-ID", raw)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET /api/v1/events: %v", err)
			}
			defer resp.Body.Close()

			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%q", resp.StatusCode, body)
			}
			if !strings.Contains(string(body), "invalid last_event_id") {
				t.Errorf("body = %q, want a bounded invalid-cursor message", body)
			}
			if n := busSubscribers(t, b); n != 0 {
				t.Errorf("bus subscribers = %d, want 0 after a rejected request", n)
			}
		})
	}
}

// TestEventsPermissions covers D25 and §11.3: the stream carries transitions of
// both resource kinds, so it declares both read permissions, and a denial
// happens before the handler subscribes to anything.
func TestEventsPermissions(t *testing.T) {
	t.Run("declared set", func(t *testing.T) {
		auth := &recordingAuthz{}
		b := bus.New()
		srv := eventsServer(b, &fakeTransitions{}, auth)

		_, frames := openEvents(t, srv, "/api/v1/events", nil)
		// A delivered live event proves the handler ran; the subscription is
		// also what makes the event possible.
		b.Publish(busEvent(1, eventsBase))
		if f := nextEventFrame(t, frames); f.id != "1" {
			t.Fatalf("id = %q, want 1: the handler did not stream", f.id)
		}

		want := []authz.Permission{authz.PermMonitorRead, authz.PermGroupRead}
		if got := auth.asked(); !equalPerms(got, want) {
			t.Errorf("permissions checked = %v, want %v", got, want)
		}
	})

	t.Run("deny by default", func(t *testing.T) {
		b := bus.New()
		tr := &fakeTransitions{}
		srv := eventsServer(b, tr, authz.DenyAll{})

		status, body, _ := get(t, srv, "/api/v1/events")
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body=%q", status, body)
		}
		if got, want := string(body), "forbidden\n"; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
		if n := busSubscribers(t, b); n != 0 {
			t.Errorf("bus subscribers = %d, want 0 for a denied request", n)
		}
		if oldest, replay := tr.calls(); oldest != 0 || replay != 0 {
			t.Errorf("log reads = (%d, %d), want none for a denied request", oldest, replay)
		}
	})
}

// TestEventsUnavailableWithoutDeps covers the documented optional Deps: without
// a bus or without the transition log the route answers 503, because a stream
// that can never deliver an event is worse than an honest error.
func TestEventsUnavailableWithoutDeps(t *testing.T) {
	for _, tc := range []struct {
		name string
		bus  *bus.Bus
		tr   TransitionReader
	}{
		{"no bus", nil, &fakeTransitions{}},
		{"no transition log", bus.New(), nil},
		{"neither", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := eventsServer(tc.bus, tc.tr, nil)

			status, body, _ := get(t, srv, "/api/v1/events")
			if status != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503; body=%q", status, body)
			}
			if got, want := string(body), "event stream unavailable\n"; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
		})
	}
}

// TestEventsReplayFailureIsGeneric covers §10.1/§13: a store fault during the
// replay is answered before any frame is written, and discloses nothing.
func TestEventsReplayFailureIsGeneric(t *testing.T) {
	b := bus.New()
	srv := eventsServer(b, &fakeTransitions{err: context.DeadlineExceeded, oldest: 1, hasOldest: true, highest: 1}, nil)

	ts := httptest.NewServer(srv.Router())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Last-Event-ID", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%q", resp.StatusCode, body)
	}
	if got, want := string(body), "event stream unavailable\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// result frames (`include=results`)
// ---------------------------------------------------------------------------

// eventsServerWithAccess builds an SSE server with an injected scope, which is
// the only way to produce a status-only or narrowly scoped stream: a real
// resolver cannot be forced into either shape for an arbitrary principal.
func eventsServerWithAccess(b *bus.Bus, tr TransitionReader, access ScopeProvider) *Server {
	return New(Deps{
		Provider:   &fakeProvider{},
		Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: access,
		Bus:         b,
		Transitions: tr,
		Log:         discardLogger(),
	})
}

// resultAt is one committed result at an instant.
func resultAt(monitorID string, at time.Time) bus.Result {
	return bus.Result{
		MonitorID:   monitorID,
		At:          at,
		State:       model.StateUp,
		Class:       model.ResultOK,
		LatencyMS:   42,
		NextCheckAt: at.Add(30 * time.Second),
	}
}

// TestEventsResultFramesOptIn covers the opt-in result frame shape: `include=results`
// turns it on, the payload carries the documented snake_case keys, timestamps
// are RFC 3339 UTC, and the frame has no id line — so it cannot advance or
// rewind the transition cursor. Transitions keep flowing with their ids on the
// same connection.
func TestEventsResultFramesOptIn(t *testing.T) {
	b := bus.New()
	srv := eventsServer(b, &fakeTransitions{}, nil)

	_, frames := openEvents(t, srv, "/api/v1/events?include=results", nil)

	at := eventsBase
	wantNext := at.Add(30 * time.Second)
	b.PublishResult(resultAt("web", at))

	f := nextEventFrame(t, frames)
	if f.event != resultEvent {
		t.Fatalf("event = %q, want %q", f.event, resultEvent)
	}
	if f.id != "" {
		t.Errorf("result frame carries id line %q; a result is not a position in the log", f.id)
	}
	p := transitionPayload(t, f)
	want := map[string]any{
		"monitor_id":    "web",
		"at":            store.FormatTime(at),
		"state":         string(model.StateUp),
		"result_class":  string(model.ResultOK),
		"latency_ms":    float64(42),
		"error":         "",
		"next_check_at": store.FormatTime(wantNext),
	}
	for key, value := range want {
		if p[key] != value {
			t.Errorf("%s = %v, want %v", key, p[key], value)
		}
	}

	// The transition stream is unaffected and still carries its cursor.
	b.Publish(busEvent(7, at))
	tf := nextEventFrame(t, frames)
	if tf.event != transitionEvent || tf.id != "7" {
		t.Fatalf("transition frame = %+v, want event %q id 7", tf, transitionEvent)
	}
}

// TestEventsResultsAreOptInByDefault pins transitions-only behavior: without
// the accepted include value, a result is never written, while a transition is.
// An unrecognized include value is transitions-only too, not a 400.
func TestEventsResultsAreOptInByDefault(t *testing.T) {
	for _, path := range []string{
		"/api/v1/events",
		"/api/v1/events?include=history",
	} {
		t.Run(path, func(t *testing.T) {
			b := bus.New()
			srv := eventsServer(b, &fakeTransitions{}, nil)
			_, frames := openEvents(t, srv, path, nil)

			b.PublishResult(resultAt("web", eventsBase))
			b.Publish(busEvent(1, eventsBase))

			f := nextEventFrame(t, frames)
			if f.event != transitionEvent || f.id != "1" {
				t.Fatalf("first frame = %+v, want the transition (a result frame leaked)", f)
			}
			expectNoEventFrame(t, frames, 100*time.Millisecond)
		})
	}
}

// TestEventsResultScopeFilter covers §11.4: a result for a monitor outside the
// connection's scope is never written, and the result stream keeps delivering
// the visible monitor's results.
func TestEventsResultScopeFilter(t *testing.T) {
	b := bus.New()
	access := staticAccess{scope: authz.Scope{Resources: map[authz.ResourceRef]bool{
		{Kind: model.KindMonitor, ID: "a"}: true,
	}}}
	srv := eventsServerWithAccess(b, &fakeTransitions{}, access)
	_, frames := openEvents(t, srv, "/api/v1/events?include=results", nil)

	b.PublishResult(resultAt("b", eventsBase))
	b.PublishResult(resultAt("a", eventsBase))

	f := nextEventFrame(t, frames)
	if f.event != resultEvent {
		t.Fatalf("event = %q, want %q", f.event, resultEvent)
	}
	if got := transitionPayload(t, f)["monitor_id"]; got != "a" {
		t.Errorf("monitor_id = %v, want a (the out-of-scope result leaked)", got)
	}
	expectNoEventFrame(t, frames, 100*time.Millisecond)
}

// TestEventsStatusOnlySuppressesResults covers §12.1: a status-only principal
// sees transitions for its published resources but never a result frame, which
// would expose latency, class or diagnostics.
func TestEventsStatusOnlySuppressesResults(t *testing.T) {
	b := bus.New()
	access := staticAccess{scope: authz.Scope{
		StatusOnly: true,
		Resources:  map[authz.ResourceRef]bool{{Kind: model.KindMonitor, ID: "a"}: true},
	}}
	srv := eventsServerWithAccess(b, &fakeTransitions{}, access)
	_, frames := openEvents(t, srv, "/api/v1/events?include=results", nil)

	b.PublishResult(resultAt("a", eventsBase))
	b.Publish(bus.Event{
		ID: 3, Kind: model.KindMonitor, ResourceID: "a",
		From: model.StateUnknown, To: model.StateUp, At: eventsBase, Cause: model.CauseCheck,
	})

	f := nextEventFrame(t, frames)
	if f.event != transitionEvent || f.id != "3" {
		t.Fatalf("first frame = %+v, want the transition: status-only must not receive results", f)
	}
	expectNoEventFrame(t, frames, 100*time.Millisecond)
}

// TestEventsResultDropDoesNotResync pins the recovery rule: a dropped result is
// counted on its own stream and never produces a resync frame, because the next
// snapshot poll heals it and a resync would disturb the transition cursor.
func TestEventsResultDropDoesNotResync(t *testing.T) {
	b := bus.New()
	srv := eventsServer(b, &fakeTransitions{}, nil)
	_, frames := openEvents(t, srv, "/api/v1/events?include=results", nil)

	// A second, deliberately undrained result subscriber guarantees the bus
	// drops a suffix, which is what the handler must ignore.
	stalled, unsub := b.SubscribeResults()
	defer unsub()
	_ = stalled

	for i := 0; i < 64*3; i++ {
		b.PublishResult(resultAt("web", eventsBase))
	}
	if got := b.DroppedResults(); got == 0 {
		t.Fatal("DroppedResults() = 0, want a counted drop")
	}
	if got := b.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0: a result drop must not move the transition marker", got)
	}

	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				return
			}
			if f.event == resyncEvent {
				t.Fatalf("result drop produced a resync frame: %+v", f)
			}
		case <-deadline:
			return
		}
	}
}

// ---------------------------------------------------------------------------
// SSE subscriber cap (§4.4) and per-subscriber resync (§4.5)
// ---------------------------------------------------------------------------

// openEventsStream performs one SSE request without requiring a 200, so a test
// can inspect the rejected response too. The body is left to the caller.
func openEventsStream(t *testing.T, baseURL string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	// srv.Handler authenticates; the default test authenticator accepts any token.
	req.Header.Set("Authorization", "Bearer dev")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	return resp
}

// TestEventsSubscriberCap covers §4.4: concurrent SSE streams are bounded. A
// stream over the cap is refused with 503, Retry-After: 5 and a JSON error body
// in the existing {"error":{"type","message"}} shape — answerable, so a client
// backs off instead of reconnecting immediately. Closing a stream releases its
// slot, so the next open succeeds rather than the daemon staying wedged at the
// cap for its lifetime.
func TestEventsSubscriberCap(t *testing.T) {
	b := bus.New()
	srv := New(Deps{
		Provider:   &fakeProvider{},
		Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{},
		Bus:         b,
		Transitions: &fakeTransitions{},
		Log:         discardLogger(),
		// The cap is a Deps seam so this test does not open 256 connections.
		MaxSSESubscribers: 2,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	first := openEventsStream(t, ts.URL)
	defer first.Body.Close()
	if first.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(first.Body)
		t.Fatalf("first stream status = %d, want 200; body=%q", first.StatusCode, body)
	}
	if got := first.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("first stream Content-Type = %q, want text/event-stream", got)
	}

	second := openEventsStream(t, ts.URL)
	defer second.Body.Close()
	if second.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(second.Body)
		t.Fatalf("second stream status = %d, want 200; body=%q", second.StatusCode, body)
	}

	// The cap is full: the third stream must be refused, not queued and not
	// accepted-and-immediately-closed. Its body is read only once the status is
	// known to be a refusal: an accepted SSE body never ends, so reading first
	// would hang when the cap is not enforced.
	third := openEventsStream(t, ts.URL)
	if third.StatusCode != http.StatusServiceUnavailable {
		third.Body.Close()
		t.Fatalf("third stream status = %d, want 503: the cap is not enforced (body not read: an accepted stream never ends)", third.StatusCode)
	}
	thirdBody, _ := io.ReadAll(third.Body)
	third.Body.Close()
	if got, want := third.Header.Get("Retry-After"), "5"; got != want {
		t.Errorf("Retry-After = %q, want %q", got, want)
	}
	if got := third.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Errorf("refused stream Content-Type = %q, want application/json", got)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(thirdBody, &doc); err != nil {
		t.Fatalf("refused body is not JSON: %v; body=%q", err, thirdBody)
	}
	rawErr, ok := doc["error"]
	if !ok || len(doc) != 1 {
		t.Fatalf("refused body keys = %v, want exactly \"error\"; body=%q", doc, thirdBody)
	}
	var apiErr struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rawErr, &apiErr); err != nil {
		t.Fatalf("decode error object: %v; body=%q", err, thirdBody)
	}
	if apiErr.Type == "" || apiErr.Message == "" {
		t.Errorf("error = {type:%q message:%q}, want both populated; body=%q", apiErr.Type, apiErr.Message, thirdBody)
	}

	// Releasing a stream releases its slot. The handler unregisters on return,
	// so give it a moment rather than assuming the connection close is visible
	// to the server instantly; a cap that never releases fails the deadline.
	first.Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	var fourth *http.Response
	for {
		resp := openEventsStream(t, ts.URL)
		if resp.StatusCode == http.StatusOK {
			fourth = resp
			break
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("stream after closing one = %d, want 200 or 503; body=%q", resp.StatusCode, body)
		}
		if time.Now().After(deadline) {
			t.Fatal("the slot of the closed stream was never released: every reopen stayed 503")
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer fourth.Body.Close()
	if got := fourth.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Errorf("stream after closing one Content-Type = %q, want text/event-stream", got)
	}
}

// TestEventsSubscriberCapDefault pins the documented default: Deps.MaxSSESubscribers
// zero means 256, and the Server exposes the resolved value so the handler does
// not re-derive it per request. The field is unexported but this test is
// in-package, so it is asserted directly.
//
// If the implementation instead keeps 0 and substitutes the default at the
// handler, this assertion must move to the effective cap; that is reported with
// the Phase 2 results rather than silently loosened.
func TestEventsSubscriberCapDefault(t *testing.T) {
	srv := New(Deps{
		Provider:   &fakeProvider{},
		Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{},
		Bus:         bus.New(),
		Transitions: &fakeTransitions{},
		Log:         discardLogger(),
	})
	const wantDefault = 256
	if got := srv.maxSSESubscribers; got != wantDefault {
		t.Fatalf("Server.maxSSESubscribers = %d, want the documented default %d: New must resolve the zero value", got, wantDefault)
	}
}

// TestEventsSubscriberCapConcurrentSubscribeUnsubscribe runs the slot
// accounting under -race: many handlers connect and disconnect at a cap far
// below the worker count, so acquire and release race continuously. Every
// response must be 200 or 503, at least one stream must be accepted, and every
// slot must be returned — a leaked slot would fail the final wait.
func TestEventsSubscriberCapConcurrentSubscribeUnsubscribe(t *testing.T) {
	const (
		cap     = 4
		workers = 32
		rounds  = 10
	)
	srv := New(Deps{
		Provider:   &fakeProvider{},
		Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{},
		Bus:               bus.New(),
		Transitions:       &fakeTransitions{},
		Log:               discardLogger(),
		MaxSSESubscribers: cap,
	})

	start := make(chan struct{})
	var (
		wg       sync.WaitGroup
		accepted atomic.Int64
	)
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for round := 0; round < rounds; round++ {
				ctx, cancel := context.WithCancel(context.Background())
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
				req = req.WithContext(authz.WithPrincipal(ctx, authz.Principal{}))
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					srv.handleEvents(rec, req)
				}()
				// Let accepted handlers hold their slot so the workers actually
				// contend for it.
				time.Sleep(200 * time.Microsecond)
				cancel()
				<-done
				switch rec.Code {
				case http.StatusOK:
					accepted.Add(1)
				case http.StatusServiceUnavailable:
				default:
					t.Errorf("stream status = %d, want 200 or 503", rec.Code)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	if accepted.Load() == 0 {
		t.Fatal("no stream was accepted; the cap check is rejecting everything")
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.sseSubscribers.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("sseSubscribers = %d after every handler returned, want 0: a slot leaked",
				srv.sseSubscribers.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// blockingSSEWriter is an http.ResponseWriter whose first body write blocks
// until unblock is called. Driving the handler with it wedges one stream
// deterministically: the handler stops draining its bus channel, its buffer
// fills, and the bus starts dropping events for that subscription alone. There
// is no dependence on socket buffer sizes or on how much of a real TCP stream a
// client happens to read.
type blockingSSEWriter struct {
	mu          sync.Mutex
	header      http.Header
	status      int
	buf         bytes.Buffer
	wrote       bool
	started     chan struct{}
	blocked     chan struct{}
	release     chan struct{}
	unblockOnce sync.Once
}

func newBlockingSSEWriter() *blockingSSEWriter {
	return &blockingSSEWriter{
		header:  make(http.Header),
		started: make(chan struct{}, 1),
		blocked: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
}

func (w *blockingSSEWriter) Header() http.Header { return w.header }

func (w *blockingSSEWriter) WriteHeader(status int) {
	w.mu.Lock()
	w.status = status
	w.mu.Unlock()
	select {
	case w.started <- struct{}{}:
	default:
	}
}

func (w *blockingSSEWriter) Flush() {}

func (w *blockingSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	first := !w.wrote
	w.wrote = true
	w.mu.Unlock()
	if first {
		select {
		case w.blocked <- struct{}{}:
		default:
		}
		<-w.release
	}
	w.mu.Lock()
	w.buf.Write(p)
	w.mu.Unlock()
	return len(p), nil
}

// unblock releases the blocked write. Safe to call more than once and from a
// cleanup function, so a failing assertion cannot leave the handler stuck.
func (w *blockingSSEWriter) unblock() { w.unblockOnce.Do(func() { close(w.release) }) }

func (w *blockingSSEWriter) statusCode() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status
}

func (w *blockingSSEWriter) body() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// waitForBody polls a blocking writer's captured body for a substring. A real
// stream could be observed with readFrames; this writer is drained by the
// handler, so polling its buffer is the equivalent observation.
func waitForBody(t *testing.T, w *blockingSSEWriter, substr string, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if strings.Contains(w.body(), substr) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestEventsSlowSubscriberResyncsOnlyItself covers §4.5: a drop is a
// subscription's own gap, so only the subscriber that fell behind is told to
// resync. A global counter resyncs every stream whenever any one client is
// slow, which turns one wedged consumer into a snapshot stampede.
//
// The healthy stream is a real HTTP SSE connection, read continuously. The
// wedged stream drives handleEvents directly against a writer that blocks on its
// first frame write, which stops the handler from draining its bus channel; the
// bus then overflows that subscription while the healthy one keeps up. The
// healthy stream must receive every transition and no resync; the wedged stream,
// once released, must receive a resync for its own gap.
//
// Not covered here: the resync frame the wedged stream would receive over a real
// socket, and the exact number of events it lost (the handler owns its
// Subscriber handle). The per-subscriber count itself is covered in
// internal/bus.
func TestEventsSlowSubscriberResyncsOnlyItself(t *testing.T) {
	b := bus.New()
	srv := eventsServer(b, &fakeTransitions{}, nil)
	// A short heartbeat makes any heartbeat-driven drop check prompt; it does
	// not change the data-frame path the assertions use.
	srv.heartbeat = 10 * time.Millisecond

	// The healthy stream first, so its subscription precedes every publish.
	_, healthy := openEvents(t, srv, "/api/v1/events", nil)

	w := newBlockingSSEWriter()
	ctx, cancel := context.WithCancel(context.Background())
	wedgedDone := make(chan struct{})
	t.Cleanup(func() {
		w.unblock()
		cancel()
		select {
		case <-wedgedDone:
		case <-time.After(5 * time.Second):
			t.Error("the wedged handler did not return after cancellation")
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	// Principal present so the heartbeat revalidation does not treat the
	// connection as unauthenticated and close it.
	req = req.WithContext(authz.WithPrincipal(ctx, authz.Principal{}))
	go func() {
		defer close(wedgedDone)
		srv.handleEvents(w, req)
	}()

	// Headers are flushed after the subscription is taken, so this proves the
	// wedged handler is subscribed.
	select {
	case <-w.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the wedged stream never wrote its headers")
	}
	if got := w.statusCode(); got != http.StatusOK {
		t.Fatalf("wedged stream status = %d, want 200", got)
	}

	// Probe: the handler receives it and blocks on the first frame write. From
	// here on it drains nothing, which is what a wedged client looks like.
	publishID := int64(1)
	b.Publish(busEvent(publishID, eventsBase))
	select {
	case <-w.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the wedged stream did not block on its first frame")
	}

	// The probe reached the healthy stream too; drain it now so the loop below
	// can assert the published chunk ids without an off-by-one.
	probe := nextEventFrame(t, healthy)
	if want := strconv.FormatInt(publishID, 10); probe.id != want {
		t.Fatalf("healthy stream probe id = %q, want %q", probe.id, want)
	}

	// Publish past the per-subscriber buffer (subscriberBuffer is in internal/bus,
	// so use a margin larger than it) while draining the healthy stream in
	// buffer-sized chunks: only the wedged subscription may overflow.
	const extra = 64 + 32
	healthyID := publishID + 1
	for start := 0; start < extra; start += 32 {
		end := min(start+32, extra)
		for i := start; i < end; i++ {
			publishID++
			b.Publish(busEvent(publishID, eventsBase))
		}
		for i := start; i < end; i++ {
			f := nextEventFrame(t, healthy)
			if f.event == resyncEvent {
				t.Fatalf("the healthy stream received a resync: a drop is one subscription's gap (§4.5)")
			}
			if f.event != transitionEvent {
				t.Fatalf("healthy stream frame = %+v, want a transition", f)
			}
			if want := strconv.FormatInt(healthyID, 10); f.id != want {
				t.Fatalf("healthy stream id = %q, want %q (it must receive every event)", f.id, want)
			}
			healthyID++
		}
	}
	expectNoEventFrame(t, healthy, 100*time.Millisecond)

	// The wedged subscriber did drop (otherwise the test would be vacuous): its
	// global marker rose even though the healthy stream kept up. The global
	// count is not what must drive resync; it only proves a drop happened.
	if got := b.Dropped(); got == 0 {
		t.Fatal("the bus counted no drops, so the test cannot exercise the per-subscriber resync path")
	}

	// Release the writer: the handler finishes its pending write, then notices
	// its own gap and tells this client alone to resync.
	w.unblock()
	if !waitForBody(t, w, "event: "+resyncEvent+"\n", 5*time.Second) {
		t.Fatalf("the wedged stream received no resync for its own overflow; body:\n%s", w.body())
	}
}
