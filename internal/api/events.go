package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

const (
	// defaultHeartbeat is the §10.3 keepalive interval. It keeps an idle
	// connection alive through proxies that reap a silent socket. Server
	// .heartbeat is the field a test shortens instead of sleeping 15s.
	defaultHeartbeat = 15 * time.Second
	// replayBatch is the page size of one catch-up read. The retained transition
	// log is the whole replay buffer (§8.1), and a backlog is paged through in
	// batches of this size rather than read in one bounded query, so a client
	// that is further behind than one batch is still replayed in full.
	replayBatch = 1000
	// replayMaxRows caps the total rows one connection will replay. A backlog
	// larger than this is not delivered partially — a partial backlog would look
	// complete to a client that cannot see the hole — the handler sends resync
	// and the client refetches the snapshot (§10.3). It also bounds a client
	// that chases a log being written faster than it is read.
	replayMaxRows = 20000
	// transitionEvent, resyncEvent and resultEvent are the event names the
	// stream carries (§10.3); resultEvent is the opt-in live result frame.
	transitionEvent = "transition"
	resyncEvent     = "resync"
	resultEvent     = "result"
	// reasonReplayUnavailable is the resync payload: retention has removed the
	// events the client asked for, so only a fresh snapshot can re-anchor it.
	reasonReplayUnavailable = "replay_unavailable"
	// defaultMaxSSESubscribers is the concurrent-stream cap when
	// Deps.MaxSSESubscribers is zero. Each stream pins a goroutine, a socket and
	// a bounded bus buffer, so an unbounded number of them is a memory and file
	// descriptor exhaustion surface (§4.4).
	defaultMaxSSESubscribers = 256
	// sseCapacityType is the stable error token of the 503 refusal.
	sseCapacityType = "stream_capacity"
	// sseWriteTimeout bounds each stream write and flush. The daemon has no
	// server-wide WriteTimeout (the stream is long-lived), so a writer that
	// stalls on a dead or wedged peer would otherwise pin this handler's
	// goroutine, slot and socket forever. The deadline is armed per write, so
	// the budget is "inactivity from now", and cleared when the handler returns.
	sseWriteTimeout = 15 * time.Second
)

// errInvalidLastEventID is the bounded 400 body for a client cursor that is not
// a transition id. Treating it as absent would silently skip the events the
// client believes it is about to receive.
var errInvalidLastEventID = errors.New("invalid last_event_id: want a non-negative integer")

// transitionFrame is the JSON payload of one `transition` event (§10.3). The
// keys are fixed by §10.3 and are snake_case; the event id appears both in the
// SSE `id:` line (which is what Last-Event-ID resumes from) and in the payload
// (which is what the panel deduplicates on).
type transitionFrame struct {
	ID           int64  `json:"id"`
	ResourceKind string `json:"resource_kind"`
	ResourceID   string `json:"resource_id"`
	FromState    string `json:"from_state"`
	ToState      string `json:"to_state"`
	At           string `json:"at"`
	Cause        string `json:"cause"`
}

// resyncFrame is the JSON payload of a `resync` event: the client refetches the
// snapshot because the transition stream alone cannot re-anchor it (§10.3).
type resyncFrame struct {
	Reason      string `json:"reason"`
	ResetCursor bool   `json:"reset_cursor,omitempty"`
}

// resultFrame is the JSON payload of one `result` event (§10.3). It has no id:
// a result is not a position in the transition log, so it is never counted by
// Last-Event-ID replay and its loss never forces a resync. next_check_at is
// empty for a monitor that is not scheduled (push, disabled).
type resultFrame struct {
	MonitorID   string `json:"monitor_id"`
	At          string `json:"at"`
	State       string `json:"state"`
	ResultClass string `json:"result_class"`
	LatencyMS   int64  `json:"latency_ms"`
	Error       string `json:"error"`
	NextCheckAt string `json:"next_check_at"`
}

// handleEvents answers GET /api/v1/events with the §10.3 SSE stream.
//
// The order of operations is the whole correctness argument:
//
//  1. Subscribe to the bus FIRST. Replaying before subscribing would leave a
//     window in which a commit between the query and the subscription is
//     delivered by neither path, and the client would never learn of it.
//  2. Then replay from the durable log, paged and bounded, and read the prune
//     floor only after those pages. A backlog too large to replay is reported
//     as resync, never truncated: rows beyond a partial replay would predate
//     the subscription and be delivered by neither path. The floor is read last
//     so a prune committed during the replay is seen and forces resync.
//  3. Deduplicate the live stream against the replayed ids, so an event
//     committed inside that window is delivered exactly once.
//
// The stream is the same durable log history reads (§8.1), so replay retention
// is transition retention and there is no third buffer to keep consistent.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.bus == nil || s.transitions == nil {
		// The route exists; its live source does not. A stream that could never
		// deliver an event is worse than an honest 503 the client can act on.
		http.Error(w, "event stream unavailable", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.log.Error("event stream: response writer cannot flush")
		http.Error(w, "event stream unavailable", http.StatusInternalServerError)
		return
	}

	// Every write and flush below runs with a per-write deadline, so a peer that
	// stops reading cannot hold this stream's goroutine, slot and socket
	// indefinitely: the write fails, the handler returns and the deferred slot
	// release frees the connection. The flusher check above is on the unwrapped
	// writer; from here on the wrapper serves both roles (its Flush calls the
	// underlying flusher directly). The clear is deferred so every return path
	// removes the deadline before the connection can be reused.
	bounded := newDeadlineResponseWriter(w, sseWriteTimeout)
	defer bounded.clearWriteDeadline()
	w = bounded
	flusher = bounded

	// The cap is taken before any read or subscription, so a refusal costs one
	// response and nothing else. Release is deferred on this handler's return,
	// which is the only place a stream ends (client close, shutdown, write
	// error), so a slot can never be retained by a dead connection.
	if !s.acquireSSESlot() {
		writeSSECapacity(w)
		return
	}
	defer s.releaseSSESlot()

	lastID, hasLast, err := parseLastEventID(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx := r.Context()

	// The scope is resolved once for the replay and refreshed on every
	// heartbeat: a resolver swap (Phase 7) then takes effect within one
	// heartbeat, including on a connection opened before the change (§11.6).
	scope, err := s.requestScope(ctx)
	if err != nil {
		s.log.Error("event stream: resolve scope", "error", err)
		http.Error(w, "event stream unavailable", http.StatusServiceUnavailable)
		return
	}

	// Step 1: subscribe before any read, so nothing committed from here on can
	// fall between the replay and the live stream.
	subscriber, events, unsubscribe := s.bus.Subscribe()
	defer unsubscribe()
	if s.afterSubscribe != nil {
		// Test seam: run after the subscription exists and before the drop
		// baseline is established, so a test can deterministically fill this
		// subscriber's buffer inside the window the baseline must not absorb.
		s.afterSubscribe()
	}

	// Results are an opt-in second stream and are live-only: they are never
	// replayed and never carry an id, so they cannot disturb the transition
	// cursor. A status-only caller is never subscribed at all: latency, class
	// and diagnostics are evidence its reduced role may not see (§12.1).
	var (
		results      <-chan bus.Result
		unsubResults func()
	)
	if wantsResults(r.URL.Query().Get("include")) && !scope.StatusOnly {
		results, unsubResults = s.bus.SubscribeResults()
		defer unsubResults()
	}

	// The bus counts the events it could not deliver to THIS subscriber. The
	// baseline is zero, not a read of the live counter: Subscribe creates a new
	// subscriber whose counter starts at zero, so zero is exactly what this
	// connection has been told about. Reading Dropped() here would absorb a drop
	// that landed between Subscribe and this line into the baseline, and that
	// gap would never force a resync. A rise at any point while this connection
	// is open — including during the replay read — means events for this client
	// were lost and it must refetch the snapshot (§10.3).
	//
	// The count is per subscriber, not global: one wedged client overflows only
	// its own buffer, and resyncing every other stream because of it would turn
	// one slow consumer into a snapshot stampede (§4.5).
	var dropped int64

	// Step 2: decide the replay, entirely before the first byte is written, so
	// a store fault is still answerable with a status code.
	var (
		replay    []model.Transition
		resync    bool
		resetLast bool
		// highest is the log's upper bound, read only when a cursor exists. A
		// stream without a cursor never resets, so its zero is unused.
		highest int64
	)
	if hasLast {
		// Read the oldest retained row, then the replay, then the prune floor.
		// Both reads are needed because they answer different questions, and the
		// floor goes LAST for the same reason the bus is subscribed FIRST: the
		// replay is only safe if the floor read cannot miss a prune that lands
		// while it runs.
		oldest, found, err := s.transitions.OldestTransitionID(ctx)
		if err != nil {
			s.log.Error("event replay: read oldest transition", "error", err)
			http.Error(w, "event stream unavailable", http.StatusServiceUnavailable)
			return
		}

		// The highest id ever issued is the upper bound of the log. A cursor
		// above it names events this database has never had: the server was
		// restored from an older backup, so the client holds transitions the
		// restored server cannot know. MAX(id) is wrong here — retention can
		// remove the newest rows, and an empty log reports none — so this reads
		// the AUTOINCREMENT counter itself (§6.6, §10.3). It is read before the
		// replay and floor so a row committed after this point is above the
		// bound and is delivered live.
		highest, err = s.transitions.HighestIssuedTransitionID(ctx)
		if err != nil {
			s.log.Error("event replay: read highest issued transition", "error", err)
			http.Error(w, "event stream unavailable", http.StatusServiceUnavailable)
			return
		}

		if lastID > highest {
			// No replay can fill a cursor above the head, and the live stream
			// would skip every id issued after the restore if the cursor stayed
			// where it is. Resync once, then continue from the head: `last` is
			// reset for this cause only, below. The comparison adds nothing to
			// the cursor, so math.MaxInt64 resyncs instead of wrapping negative.
			resync = true
			resetLast = true
		} else {
			switch {
			case !found:
				// No rows are retained, so there is nothing to replay. Whether a
				// resuming client has lost anything depends on the floor, which is
				// read below; the decision is deferred to that read rather than
				// guessed from `found` alone.
			case lastID < oldest-1:
				// Retention removed the gap: the client's next event may never
				// exist. Tell it to refetch the snapshot and continue live.
				//
				// This is `lastID+1 < oldest` written without the addition: ids
				// start at 1, so oldest-1 cannot underflow, and lastID+1 would
				// overflow to a negative value at math.MaxInt64 and resync a cursor
				// that is as far ahead as it could possibly be.
				resync = true
			default:
				if replay, resync, err = replayGap(ctx, s.transitions, lastID, replayBatch, replayMaxRows); err != nil {
					s.log.Error("event replay: read transitions", "error", err)
					http.Error(w, "event stream unavailable", http.StatusServiceUnavailable)
					return
				}
			}

			// Read the floor after the replay pages, not before them. The live bus
			// subscription was taken before every read here, so events committed
			// after the replay read arrive live. A delete committed before this
			// floor read is visible in it: anything it removed above the cursor
			// raises the floor above the cursor and forces the resync below. And in
			// the no-resync case every id at or below the floor is at or below
			// lastID, which the client has already seen. A delete committed after
			// this floor read cannot reopen the window either: the rows above
			// lastID are already in the replay and are served from memory, so a
			// later prune can only remove ids that are in that replay (delivered
			// anyway) or above it (delivered live). Reading the floor last is what
			// closes the window: reading it first would let a prune commit in
			// between, after which the replay would omit the deleted ids while the
			// stale floor did not trigger a resync — the client would silently skip
			// events that existed when it connected.
			floor, hasFloor, err := s.transitions.ReplayFloor(ctx)
			if err != nil {
				s.log.Error("event replay: read replay floor", "error", err)
				http.Error(w, "event stream unavailable", http.StatusServiceUnavailable)
				return
			}
			if !found {
				// The table is empty, so nothing was replayed above. The floor
				// decides whether that is a loss or not. It is the highest id
				// retention ever deleted; on an upgraded database it is seeded from
				// the AUTOINCREMENT high-water mark, so it can sit at the last id
				// ever issued even when no row survives. A cursor at or above the
				// floor has therefore seen every event that ever existed and has
				// nothing missing — resyncing it would make it refetch the snapshot
				// on every reconnect until a new event appears. Only a cursor below
				// the floor can have missed pruned events (possibly all of them),
				// and cursor 0 is a first-time client with nothing to lose.
				//
				// Without a floor row (a hand-built or partially upgraded database)
				// there is no boundary to compare against, so any position is
				// treated conservatively as possibly incomplete.
				if hasFloor {
					resync = lastID > 0 && lastID < floor
				} else {
					resync = lastID > 0
				}
			} else if hasFloor && lastID < floor {
				// Pruning keeps one anchor per resource, so the retained IDs are
				// sparse. MIN(id) can therefore sit at or below the cursor while an
				// interior event was deleted (retained [1,3,4], deleted 2): the
				// oldest check above sees 1 and would replay 3 and 4 as if the log
				// were contiguous, silently skipping 2 forever. The floor is the
				// highest id ever deleted, so a cursor below it has a hole. A cursor
				// exactly at the floor is replayable: the floor id itself is gone,
				// but the client says it has already seen it, and every id above the
				// floor is retained.
				resync = true
				replay = nil
			}
		}
	}

	h := w.Header()
	// text/event-stream with an explicit charset, no caching, and the
	// proxy-buffering opt-out nginx and friends need to forward frames as they
	// are written (§10.3).
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// last is the highest id the client has been told about. It starts at the
	// client's cursor and only ever moves forward, which is what makes the live
	// stream exactly-once against the replay (step 3).
	//
	// Other resync causes deliberately leave it at the cursor: the client is
	// still where it says it is, and re-sending ids it already applied would
	// make it replay a transition over a snapshot that already includes it.
	//
	// The cursor-above-the-head case is the exception. That cursor names events
	// this server does not have, so keeping it would skip every id issued after
	// the restore. The snapshot the client refetches has the current server
	// state, so the stream continues from the highest issued id instead.
	last := lastID
	if resetLast {
		last = highest
	}
	if resync {
		if err := writeResync(w, resetLast); err != nil {
			return
		}
		flusher.Flush()
	}
	for _, t := range replay {
		if t.ID <= last {
			continue
		}
		// Replay obeys the same per-resource filter as the live path: a
		// transition the caller may not see is not delivered and does not
		// advance the cursor. The client's snapshot is authoritative, so a
		// cursor that jumps over a skipped id cannot strand it (§10.3, §11.4).
		if !scope.Contains(t.ResourceKind, t.ResourceID) {
			continue
		}
		if err := writeTransition(w, t); err != nil {
			return
		}
		last = t.ID
	}
	if len(replay) > 0 {
		flusher.Flush()
	}

	heartbeat := time.NewTicker(s.heartbeat)
	defer heartbeat.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			// Re-run the route's permission checks and refresh the scope. A
			// failed check is a revocation: the stream closes without a data
			// frame, and the client's reconnect receives 401/403 (§11.6).
			if !s.recheckEvents(ctx, &scope) {
				return
			}
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
			if next := subscriber.Dropped(); dropGap(next, dropped) {
				dropped = next
				if err := writeResync(w, false); err != nil {
					return
				}
				flusher.Flush()
			}
		case event, ok := <-events:
			if !ok {
				// The bus was closed under us (daemon shutdown): the stream
				// ends rather than hanging on a channel that can never deliver.
				return
			}
			if event.ID <= last {
				// Already replayed, or already sent: the live path never
				// duplicates an id, so the client applies each transition once.
				continue
			}
			if !scope.Contains(event.Kind, event.ResourceID) {
				// Not the caller's resource: nothing is written and the cursor
				// is not advanced. The snapshot is authoritative, so the client
				// is not missing state it may see (§10.3, §11.4).
				continue
			}
			if err := writeTransitionEvent(w, event); err != nil {
				return
			}
			last = event.ID
			flusher.Flush()
			if next := subscriber.Dropped(); dropGap(next, dropped) {
				dropped = next
				if err := writeResync(w, false); err != nil {
					return
				}
				flusher.Flush()
			}
		case result, ok := <-results:
			if !ok {
				// The bus was closed under us (daemon shutdown).
				return
			}
			// Results are filtered, never buffered or replayed. A status-only
			// scope suppresses them even if a revalidation changed the role
			// after the subscription was taken. A result drop is deliberately
			// not a reason to resync: the next snapshot poll heals the gap, and
			// a resync here would disturb the transition cursor.
			if scope.StatusOnly || !scope.Contains(model.KindMonitor, result.MonitorID) {
				continue
			}
			if err := writeResultEvent(w, result); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// dropGap reports whether a subscriber's live drop counter differs from the
// baseline this connection last resynced for.
//
// The test is `!=`, not `>`: dropped is a signed int64, so `>` would miss a
// counter that wrapped past the baseline and became numerically smaller, and
// the client would never be told to refetch the snapshot (§10.3).
func dropGap(next, baseline int64) bool { return next != baseline }

// acquireSSESlot takes one of the server's concurrent-stream slots, reporting
// whether one was free. The compare-and-swap loop is what makes the cap exact
// under concurrent connects: a read-then-increment would let two requests both
// observe capacity and exceed the cap by one per race.
func (s *Server) acquireSSESlot() bool {
	for {
		current := s.sseSubscribers.Load()
		if current >= int64(s.maxSSESubscribers) {
			return false
		}
		if s.sseSubscribers.CompareAndSwap(current, current+1) {
			return true
		}
	}
}

// releaseSSESlot returns a slot taken by acquireSSESlot. The handler calls it
// exactly once through defer.
func (s *Server) releaseSSESlot() {
	s.sseSubscribers.Add(-1)
}

// writeSSECapacity answers 503 for a stream over the concurrent-stream cap. It
// is JSON in the same {"error":{"type","message"}} shape as the other bounded
// refusals, and Retry-After tells the client when reconnecting is worthwhile.
// The message is a fixed, server-constructed string: it never echoes a request
// value.
func writeSSECapacity(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(historyErrorDocument{Error: historyError{
		Type:    sseCapacityType,
		Message: "too many concurrent event streams; retry after the indicated delay",
	}})
}

// recheckEvents revalidates the caller, re-runs the SSE route's permission
// checks and refreshes *scope. It returns false when the credential no longer
// exists, the caller no longer holds the route's permissions, or the resolver
// cannot produce a scope: every one of those is a reason to close the stream
// rather than keep delivering (§11.6).
//
// Revalidate is what makes a resolver swap revoke an open stream: the Principal
// in the request context was captured at authentication time, so authorizing it
// again would keep using its stale role. When the Authenticator can re-read the
// credential (authz.Validator — Resolver, Swapper, AllowAll), the refreshed
// Principal with its current role is the input to both the permission checks and
// the scope refresh.
func (s *Server) recheckEvents(ctx context.Context, scope *authz.Scope) bool {
	p, ok := authz.PrincipalFrom(ctx)
	if !ok {
		return false
	}
	if v, ok := s.authn.(authz.Validator); ok {
		fresh, valid := v.Revalidate(p)
		if !valid {
			return false
		}
		p = fresh
	}
	for _, perm := range eventsPermissions {
		if err := s.authorizer.Authorize(ctx, p, perm, authz.ResourceRef{}); err != nil {
			return false
		}
	}
	next, err := s.access.Scope(ctx, p)
	if err != nil {
		return false
	}
	*scope = next
	return true
}

// replayGap reads the durable transition log from lastID up to the head, paging// through TransitionsAfter in batches of batch rows. It returns every row with
// id > lastID, oldest first, and resync true when the replay must be abandoned
// in favour of a fresh snapshot.
//
// Paging is what closes the §10.3 gap a single bounded read leaves: a backlog
// larger than one batch must still be replayed in full, or the rows past the
// first page — which predate the live subscription and so are delivered by no
// other path — would be silently dropped. A batch shorter than batch is the
// signed exhaustion signal; an empty page may never be produced while rows
// remain, so a short batch is what ends the loop.
//
// max bounds the total work. When more than max rows remain, the whole replay is
// abandoned rather than truncated: a partial backlog delivered as if complete is
// indistinguishable, to a client that cannot see the hole, from a log with no
// further events. The caller reports resync and the client refetches the
// snapshot (§10.3). The bound also stops a client from chasing a log written
// faster than it is read.
func replayGap(ctx context.Context, reader TransitionReader, lastID int64, batch, max int) ([]model.Transition, bool, error) {
	if batch < 1 || max < 1 {
		return nil, false, nil
	}
	rows := make([]model.Transition, 0, batch)
	cursor := lastID
	for {
		page, err := reader.TransitionsAfter(ctx, cursor, batch)
		if err != nil {
			return nil, false, err
		}
		if len(page) == 0 {
			return rows, false, nil
		}
		// Checked before appending: a full batch proves more rows may remain, so
		// exceeding max here cannot be an exhausted log in disguise.
		if len(rows)+len(page) > max {
			return nil, true, nil
		}
		rows = append(rows, page...)
		cursor = page[len(page)-1].ID
		if len(page) < batch {
			return rows, false, nil
		}
	}
}

// parseLastEventID reads the client's cursor, from the Last-Event-ID header
// first and the last_event_id query parameter second (§10.3 allows either; the
// query form exists for clients that cannot set a header, such as a browser
// EventSource that is being reconstructed).
func parseLastEventID(r *http.Request) (int64, bool, error) {
	raw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	}
	if raw == "" {
		return 0, false, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 0 {
		return 0, false, errInvalidLastEventID
	}
	return id, true, nil
}

// writeTransition writes one replayed transition of the durable log.
func writeTransition(w io.Writer, t model.Transition) error {
	return writeEventFrame(w, t.ID, transitionEvent, transitionFrame{
		ID:           t.ID,
		ResourceKind: string(t.ResourceKind),
		ResourceID:   t.ResourceID,
		FromState:    string(t.FromState),
		ToState:      string(t.ToState),
		At:           store.FormatTime(t.At),
		Cause:        string(t.Cause),
	})
}

// writeTransitionEvent writes one live transition off the bus.
func writeTransitionEvent(w io.Writer, e bus.Event) error {
	return writeEventFrame(w, e.ID, transitionEvent, transitionFrame{
		ID:           e.ID,
		ResourceKind: string(e.Kind),
		ResourceID:   e.ResourceID,
		FromState:    string(e.From),
		ToState:      string(e.To),
		At:           store.FormatTime(e.At),
		Cause:        string(e.Cause),
	})
}

// writeResultEvent writes one live result off the bus. It carries no id line:
// results are not positions in the transition log, so a client must never
// resume from one. An unscheduled monitor (push, disabled) gets an empty
// next_check_at rather than the zero timestamp.
func writeResultEvent(w io.Writer, r bus.Result) error {
	next := ""
	if !r.NextCheckAt.IsZero() {
		next = store.FormatTime(r.NextCheckAt)
	}
	return writeEventFrame(w, 0, resultEvent, resultFrame{
		MonitorID:   r.MonitorID,
		At:          store.FormatTime(r.At),
		State:       string(r.State),
		ResultClass: string(r.Class),
		LatencyMS:   r.LatencyMS,
		Error:       r.Err,
		NextCheckAt: next,
	})
}

// writeResync writes the resync frame. It carries no id: it is not a position
// in the transition log, and attaching one would let a client resume from a
// point it never held.
func writeResync(w io.Writer, resetCursor bool) error {
	return writeEventFrame(w, 0, resyncEvent, resyncFrame{Reason: reasonReplayUnavailable, ResetCursor: resetCursor})
}

// writeEventFrame writes one SSE frame — the optional id line, the event name
// and the JSON payload — terminated by the blank line that dispatches it. An id
// of 0 means "no id line".
//
// Every frame is written with one WriteString so a frame is never split across
// two writes, which a proxy could deliver as two events.
func writeEventFrame(w io.Writer, id int64, event string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		// Unreachable for the fixed structs above, but the writer must not
		// corrupt the stream if a field ever becomes unmarshalable.
		return err
	}
	var sb strings.Builder
	if id > 0 {
		fmt.Fprintf(&sb, "id: %d\n", id)
	}
	fmt.Fprintf(&sb, "event: %s\ndata: %s\n\n", event, data)
	_, err = io.WriteString(w, sb.String())
	return err
}
