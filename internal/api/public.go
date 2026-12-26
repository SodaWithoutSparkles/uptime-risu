package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/history"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

const (
	// publicHistoryResults is the fixed results page of the public history
	// route. A chart needs the recent checks and nothing more, and a fixed page
	// means the caller cannot grow the response (D9.3, §8.4).
	publicHistoryResults = 200

	// defaultPublicIncidentPage and maxPublicIncidentPage bound the public
	// incident listing: a public page is small by design, and the cap keeps the
	// anonymous surface from becoming an unbounded read (D9.5, §8.4).
	defaultPublicIncidentPage = 50
	maxPublicIncidentPage     = 200

	// defaultMaxPublicHistory is the concurrent anonymous-history cap when
	// Deps.MaxPublicHistory is zero. One request can read a 90-day window's
	// transitions and observations into memory, so an unbounded number of them
	// is a memory-exhaustion surface on the one history route that needs no
	// credential (§4.4, D9.3).
	defaultMaxPublicHistory = 32
	// maxPublicBulkResources bounds the number of published resources returned
	// by a single GET /api/v1/status/history request.
	maxPublicBulkResources = 200
	// publicHistoryCapacityType is the stable error token of the 503 refusal.
	publicHistoryCapacityType = "history_capacity"

	// publicHistoryWriteTimeout bounds the response write of the anonymous
	// history route. The handler holds a capacity slot through the write and the
	// daemon sets no server-wide WriteTimeout (the SSE stream is long-lived), so
	// a client that stops reading would otherwise pin the slot forever (§4.4,
	// D9.3). It is deliberately not a server setting: only this route needs it.
	publicHistoryWriteTimeout = 15 * time.Second

	// publicBulkHistoryBuildTimeout bounds the detached singleflight build for
	// GET /api/v1/status/history so a stalled store read cannot hold a capacity
	// slot or coalesce entry indefinitely after the leader disconnects.
	publicBulkHistoryBuildTimeout = 15 * time.Second

	// PublicHistoryBodyReadTimeout bounds the read side of a body-bearing
	// request to the route. The handler never reads a body, so after it returns
	// the server's cleanup is what drains one; with only ReadHeaderTimeout set
	// on the daemon, an unfinished body could otherwise pin the connection and
	// its goroutine indefinitely (§4.4, D9.3). Five seconds is the cleanup's
	// budget, not the request's: a bodyless request sets no read deadline.
	//
	// It is exported because the daemon's outer handler applies the same bound
	// from the connection's actual remaining deadline, and one number keeps the
	// two layers in agreement.
	PublicHistoryBodyReadTimeout = 5 * time.Second
)

// The anonymous history route's shape. ServeMux matches it segment by segment
// against the escaped path (Go 1.22: the path is cleaned and split on literal
// slashes, then each segment is unescaped before it is compared), so the matcher
// below does the same. statusHistoryPath in api.go is the serving pattern.
const (
	publicHistoryAPILiteral     = "api"
	publicHistoryVersionLiteral = "v1"
	publicHistoryStatusLiteral  = "status"
	publicHistoryHistoryLiteral = "history"
)

// IsPublicHistoryPath reports whether the escaped request path resolves to the
// anonymous history route: /api/v1/status/{id}/history with exactly one
// non-empty id segment, which is the segment shape ServeMux's {id} matches.
//
// The argument is the escaped path (r.URL.EscapedPath()), not the decoded
// r.URL.Path, because the router's segmentation happens before unescaping. A %2F
// inside the id is therefore part of that one segment — ServeMux routes
// /api/v1/status/a%2Fb/history to the history handler with id "a/b" — so the
// matcher must accept it too, or the bound and its marker are skipped exactly
// where the handler is reached. Splitting the decoded path instead would treat
// the escaped slash as a separator and disagree with the router.
//
// Each literal segment is unescaped before it is compared, so a percent-encoded
// route literal (%68istory) matches. Literal dot segments and duplicate slashes
// are cleaned away as the router's path cleaning does; those spellings still
// resolve to the route (or to its redirect) and need the same body bound. A
// trailing slash is not the anonymous route — ServeMux routes it to the
// authenticated /api/v1/ prefix — but the request still declares the same body
// and needs the same cleanup bound whichever answer it gets.
//
// It is exported for the daemon's outer router, which must apply the body bound
// before its mux: the mux answers a cleaned path with its own redirect, before
// the API handler's matcher can run, and one matcher keeps every spelling in
// agreement.
func IsPublicHistoryPath(escapedPath string) bool {
	// path.Clean removes dot segments and duplicate slashes and drops a trailing
	// slash, which is what makes every cleaned spelling match. It only splits on
	// literal slashes, so an escaped %2F stays inside its segment, exactly as
	// ServeMux's cleaning leaves it.
	//
	// The split is bounded at the route's segment count plus one: SplitN then
	// returns at most seven entries, so an unrelated path with any number of
	// segments costs one fixed-size slice instead of one entry per segment.
	// Anything longer than the route lands as a seventh entry and is rejected by
	// the length check, which is the same answer the unbounded split gave.
	segments := strings.SplitN(path.Clean(escapedPath), "/", 7)
	if len(segments) != 6 || segments[0] != "" {
		return false
	}
	if !segmentIs(segments[1], publicHistoryAPILiteral) ||
		!segmentIs(segments[2], publicHistoryVersionLiteral) ||
		!segmentIs(segments[3], publicHistoryStatusLiteral) ||
		!segmentIs(segments[5], publicHistoryHistoryLiteral) {
		return false
	}
	id, err := url.PathUnescape(segments[4])
	return err == nil && id != ""
}

// segmentIs reports whether one escaped path segment unescapes to want. An
// invalid escape matches nothing.
func segmentIs(segment, want string) bool {
	decoded, err := url.PathUnescape(segment)
	return err == nil && decoded == want
}

// declaresRequestBody reports whether the request declares a body. ContentLength
// -1 (an upload of unknown length) is a declared body: the bound is about the
// connection's cleanup, not about what a handler chooses to read.
func declaresRequestBody(r *http.Request) bool {
	return r.ContentLength != 0 || len(r.TransferEncoding) > 0
}

// publicHistoryBodyBoundKey marks a request whose body-cleanup bound an outer
// handler already applied. The daemon's router wraps the API and both layers run
// the same matcher, so the marker keeps the inner one from re-arming a fresh 5 s
// deadline over the outer one's capped deadline.
type publicHistoryBodyBoundKey struct{}

// publicHistoryBodyBoundApplied reports whether an outer handler already applied
// the body bound to this request.
func publicHistoryBodyBoundApplied(r *http.Request) bool {
	_, ok := r.Context().Value(publicHistoryBodyBoundKey{}).(bool)
	return ok
}

// MarkPublicHistoryBodyBound records on r that an outer handler already applied
// the anonymous history route's body-cleanup bound, so the API-level guard and
// the route's own guard leave that connection deadline in place instead of
// arming a fresh one over it. The daemon's outer handler uses it after capping
// the bound at the connection's actual remaining read deadline, which this
// package cannot see.
func MarkPublicHistoryBodyBound(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), publicHistoryBodyBoundKey{}, true))
}

// boundPublicHistoryBody applies the body-cleanup bound to one request, reporting
// whether it did. A request that does not resolve to the anonymous history route
// or declares no body is untouched: the bound is about the connection's cleanup,
// not about what a handler chooses to read.
//
// readTimeout is the server's configured risu.networking.read_timeout, or zero
// when the caller does not know it (a direct api.Handler user), in which case the
// fresh 5 s budget stands uncapped. With it, the fresh deadline is capped so it
// cannot extend the connection's remaining global budget: net/http starts its
// read deadline when the connection is accepted and holds the headers to
// config.ReadHeaderTimeout, so the latest the request can have started is
// now-config.ReadHeaderTimeout, leaving at most
// readTimeout-config.ReadHeaderTimeout of the global budget. A fresh 5 s after a
// slow header read would otherwise outlive the global deadline it must not
// extend.
//
// The deadline is deliberately left armed: it has to outlive the handler to
// bound the server's drain of an unread body. Connection: close says the
// connection will not be reused.
func boundPublicHistoryBody(w http.ResponseWriter, r *http.Request, readTimeout time.Duration) bool {
	// The body check comes first: it is a field read, while the matcher cleans
	// and splits the path. api.Handler sees every request, and only a
	// body-bearing one needs the route looked up.
	if !declaresRequestBody(r) || !IsPublicHistoryPath(r.URL.EscapedPath()) {
		return false
	}
	w.Header().Set("Connection", "close")
	window := PublicHistoryBodyReadTimeout
	if readTimeout > 0 {
		if remaining := readTimeout - config.ReadHeaderTimeout; remaining < window {
			window = remaining
		}
	}
	// ErrNotSupported (an in-process recorder, for example) only means this
	// connection cannot carry the bound; the answer is still written.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(window))
	return true
}

// WithPublicHistoryBodyBound applies the body-cleanup bound to the anonymous
// history route before next can answer the request. It is the outermost wrapper
// on both layers that serve the route: api.Handler uses it for direct handler
// users, and the daemon's router uses it outside its mux, because the mux answers
// a dot segment, a duplicate slash or a percent-encoded spelling with its own
// redirect (or 404/401/204) before the API handler runs. handlePublicHistory's
// own guard only covers requests that reach it, while OPTIONS is answered by
// withCORS and an unauthenticated POST by authz.RequireAuthentication; all of
// those would otherwise leave a declared body to the server's HTTP/1 cleanup with
// only ReadHeaderTimeout set on the daemon, pinning the socket and its goroutine
// (§4.4, D9.3).
//
// readTimeout is the server's read timeout; see boundPublicHistoryBody for the
// cap it puts on the deadline. A request already bounded by an outer handler is
// passed through untouched, so the shorter capped deadline is never replaced.
func WithPublicHistoryBodyBound(next http.Handler, readTimeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !publicHistoryBodyBoundApplied(r) && boundPublicHistoryBody(w, r, readTimeout) {
			r = MarkPublicHistoryBodyBound(r)
		}
		next.ServeHTTP(w, r)
	})
}

// publicStatusDocument is the anonymous status representation of §12.1. It is
// deliberately narrower than the authenticated snapshot: identity and state
// only, and only for resources marked published.
type publicStatusDocument struct {
	Probe       probeReport           `json:"probe"`
	GeneratedAt string                `json:"generated_at"`
	Monitors    []publicMonitorReport `json:"monitors"`
	Groups      []publicGroupReport   `json:"groups"`
}

// publicMonitorReport is the whitelisted public monitor row. There is no
// diagnostic, result class, timestamp, latency, scheduling or policy field.
type publicMonitorReport struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

// publicGroupReport is the whitelisted public group row. Children are published
// children only; WithheldChildren counts the rest without naming them.
type publicGroupReport struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	State            string   `json:"state"`
	Children         []string `json:"children"`
	WithheldChildren int      `json:"withheld_children"`
}

// publicResourceReport is one whitelisted public resource row: the identity and
// state the public list already exposes. Published is always true on this
// surface — an unpublished resource is a 404, not a row with a flag — and it is
// carried because the document shape states it (D9.1).
type publicResourceReport struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Published bool   `json:"published"`
}

// publicResourceDocument is the anonymous detail document (D9.1). Children and
// WithheldChildren are pointers so a group always carries both keys, even when
// every child is withheld, while a monitor carries neither.
type publicResourceDocument struct {
	Resource publicResourceReport `json:"resource"`
	// Children are the group's published children only.
	Children *[]publicResourceReport `json:"children,omitempty"`
	// WithheldChildren counts the rest without naming them.
	WithheldChildren *int `json:"withheld_children,omitempty"`
}

// publicHistoryDocument is the anonymous auto-history envelope: the
// authenticated history document minus config_generation, with results reduced
// to the availability and latency the public charts need (D9.2, D9.3). It is a
// separate type rather than a projection of historyDocument so the omission is
// structural: there is no generation field to forget to clear.
type publicHistoryDocument struct {
	Resource                 historyResource   `json:"resource"`
	Window                   historyWindow     `json:"window"`
	Resolution               string            `json:"resolution"`
	Availability             *float64          `json:"availability"`
	CoveredSeconds           int64             `json:"covered_seconds"`
	Coverage                 float64           `json:"coverage"`
	MaxObservationGapSeconds int64             `json:"max_observation_gap_seconds"`
	Observations             int               `json:"observations"`
	Downsampled              bool              `json:"downsampled"`
	IntervalBucketSeconds    int64             `json:"interval_bucket_seconds"`
	Intervals                []historyInterval `json:"intervals"`
	// Results is always present for a monitor, possibly empty, and absent for a
	// group: a pointer distinguishes "no check results apply" from "none in the
	// window".
	Results *[]publicHistoryResult `json:"results,omitempty"`
}

// publicHistoryResult is one check result on the public surface: timestamp,
// outcome and latency only. The error text, result class and metadata can carry
// internal addresses and tokens, so they are never projected (D9.2, D9.3).
type publicHistoryResult struct {
	At        string `json:"at"`
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latency_ms"`
}

// publicIncidentDocument is one public incident row (D9.2): no diagnostics, no
// acknowledgement, no result class and no resource block. The resource is the
// one the route names.
type publicIncidentDocument struct {
	ID         int64   `json:"id"`
	State      string  `json:"state"`
	OpenedAt   string  `json:"opened_at"`
	ResolvedAt *string `json:"resolved_at"`
	// DurationS is the failure period in seconds: to resolved_at for a closed
	// incident and to now for an open one.
	DurationS int64 `json:"duration_s"`
}

// publicIncidentListDocument is the bounded public incident listing.
type publicIncidentListDocument struct {
	Incidents []publicIncidentDocument `json:"incidents"`
}

// publicSnapshot reads the snapshot every public drill-down route needs. false
// means the response is already written: the public view is disabled (404, the
// same answer an undeclared route gets) or the snapshot is unavailable (503).
func (s *Server) publicSnapshot(w http.ResponseWriter, r *http.Request) (engine.Snapshot, bool) {
	if !s.publicStatus.Load() {
		http.NotFound(w, r)
		return engine.Snapshot{}, false
	}
	snap, err := s.provider.Snapshot(r.Context())
	if err != nil {
		s.log.Error("public snapshot failed", "error", err)
		http.Error(w, "status unavailable", http.StatusServiceUnavailable)
		return engine.Snapshot{}, false
	}
	return snap, true
}

// publishedResourceOf resolves id to a resource the public view may expose.
// Monitors win a collision with a group id, the same rule handlePublicStatus
// applies to its child maps. An unknown id and an unpublished resource are the
// same miss: the two are indistinguishable from outside (D9.1).
func publishedResourceOf(snap engine.Snapshot, id string) (model.ResourceKind, bool) {
	for _, m := range snap.Monitors {
		if m.ID == id {
			return model.KindMonitor, m.Published
		}
	}
	for _, g := range snap.Groups {
		if g.ID == id {
			return model.KindGroup, g.Published
		}
	}
	return "", false
}

// publicResourceIndex maps every configured id to its public row. Monitors are
// written last, so a monitor wins a collision with a group id, matching the
// public list's resolution.
func publicResourceIndex(snap engine.Snapshot) map[string]publicResourceReport {
	index := make(map[string]publicResourceReport, len(snap.Monitors)+len(snap.Groups))
	for _, g := range snap.Groups {
		index[g.ID] = publicResourceReport{
			Kind: string(model.KindGroup), ID: g.ID, Name: g.Name,
			State: string(g.State), Published: g.Published,
		}
	}
	for _, m := range snap.Monitors {
		index[m.ID] = publicResourceReport{
			Kind: string(model.KindMonitor), ID: m.ID, Name: m.Name,
			State: string(m.State), Published: m.Published,
		}
	}
	return index
}

// publicResourceDocumentOf builds the detail document for an already-resolved,
// published resource.
func publicResourceDocumentOf(snap engine.Snapshot, kind model.ResourceKind, id string) publicResourceDocument {
	index := publicResourceIndex(snap)
	doc := publicResourceDocument{Resource: index[id]}
	// The caller only reaches this function for a published resource, so the
	// flag is a fact of the response rather than of the index row.
	doc.Resource.Published = true
	if kind != model.KindGroup {
		return doc
	}
	for _, g := range snap.Groups {
		if g.ID != id {
			continue
		}
		children := make([]publicResourceReport, 0, len(g.Children))
		withheld := 0
		for _, child := range g.Children {
			row, ok := index[child]
			if !ok || !row.Published {
				withheld++
				continue
			}
			children = append(children, row)
		}
		doc.Children = &children
		doc.WithheldChildren = &withheld
		break
	}
	return doc
}

// publicHistoryDocumentOf copies the authenticated auto-history envelope onto
// the public one, dropping the generation and whatever results the caller asked
// for; the public handler adds its own reduced results.
func publicHistoryDocumentOf(doc historyDocument) publicHistoryDocument {
	return publicHistoryDocument{
		Resource:                 doc.Resource,
		Window:                   doc.Window,
		Resolution:               doc.Resolution,
		Availability:             doc.Availability,
		CoveredSeconds:           doc.CoveredSeconds,
		Coverage:                 doc.Coverage,
		MaxObservationGapSeconds: doc.MaxObservationGapSeconds,
		Observations:             doc.Observations,
		Downsampled:              doc.Downsampled,
		IntervalBucketSeconds:    doc.IntervalBucketSeconds,
		Intervals:                doc.Intervals,
	}
}

// publicIncidentDocumentOf projects one stored incident onto the public row.
// The duration and resolution logic is incidentDocumentOf's, not a second
// implementation: only the published keys shrink.
func publicIncidentDocumentOf(in store.Incident, now time.Time) publicIncidentDocument {
	doc := incidentDocumentOf(in, now)
	state := "resolved"
	if doc.Open {
		state = "open"
	}
	return publicIncidentDocument{
		ID:         doc.ID,
		State:      state,
		OpenedAt:   doc.OpenedAt,
		ResolvedAt: doc.ResolvedAt,
		DurationS:  doc.DurationSeconds,
	}
}

// handlePublicResource answers GET /api/v1/status/{id} (D9.1): the detail of one
// published monitor or group. An unpublished or unknown id is 404, exactly as a
// disabled public view is; the route is anonymous and never answers 401.
func (s *Server) handlePublicResource(w http.ResponseWriter, r *http.Request) {
	snap, ok := s.publicSnapshot(w, r)
	if !ok {
		return
	}
	kind, published := publishedResourceOf(snap, r.PathValue("id"))
	if !published {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(publicResourceDocumentOf(snap, kind, r.PathValue("id"))); err != nil {
		s.log.Error("write public resource detail", "error", err)
	}
}

// acquirePublicHistorySlot takes one of the server's concurrent anonymous
// history slots, reporting whether one was free. The compare-and-swap loop is
// what makes the cap exact under concurrent requests: a read-then-increment
// would let two requests both observe capacity and exceed the cap by one per
// race.
func (s *Server) acquirePublicHistorySlot() bool {
	for {
		current := s.publicHistoryInflight.Load()
		if current >= int64(s.maxPublicHistory) {
			return false
		}
		if s.publicHistoryInflight.CompareAndSwap(current, current+1) {
			return true
		}
	}
}

// releasePublicHistorySlot returns a slot taken by acquirePublicHistorySlot.
// The handler or detached build that owns the slot releases it exactly once.
func (s *Server) releasePublicHistorySlot() {
	s.publicHistoryInflight.Add(-1)
}

// writePublicHistoryCapacity answers 503 for an anonymous history request over
// the concurrent-request cap. It is JSON in the same
// {"error":{"type","message"}} shape as the other bounded refusals, and
// Retry-After tells the client when retrying is worthwhile. The message is a
// fixed, server-constructed string: it never echoes a request value.
func writePublicHistoryCapacity(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(historyErrorDocument{Error: historyError{
		Type:    publicHistoryCapacityType,
		Message: "too many concurrent history requests; retry after the indicated delay",
	}})
}

// deadlineResponseWriter arms a write deadline on every response write and
// flush. The deadline is set in Write, WriteHeader and Flush, right before the
// bytes go out; the handler clears it once on return. The timeout is therefore
// the write's budget: no read or validation work can spend it before the first
// byte, and a stalled reader cannot hold the route's capacity slot, or an SSE
// stream's goroutine and socket, indefinitely.
//
// A writer that cannot carry a deadline (http.ErrNotSupported — an in-process
// recorder, for example) still answers: the bound is a best effort, never a
// reason to fail the response. Unwrap keeps http.ResponseController able to
// reach the underlying writer's other optional interfaces through this wrapper.
type deadlineResponseWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
	timeout    time.Duration
}

func newDeadlineResponseWriter(w http.ResponseWriter, timeout time.Duration) *deadlineResponseWriter {
	return &deadlineResponseWriter{
		ResponseWriter: w,
		controller:     http.NewResponseController(w),
		timeout:        timeout,
	}
}

// arm refreshes the deadline from now. Every write re-arms, so the bound is
// "inactivity from now", not a total budget for the whole response.
func (w *deadlineResponseWriter) arm() {
	// ErrNotSupported, and any other error, means this connection cannot carry
	// the bound: the response is still written, just unbounded.
	_ = w.controller.SetWriteDeadline(time.Now().Add(w.timeout))
}

func (w *deadlineResponseWriter) WriteHeader(status int) {
	w.arm()
	w.ResponseWriter.WriteHeader(status)
}

func (w *deadlineResponseWriter) Write(b []byte) (int, error) {
	w.arm()
	return w.ResponseWriter.Write(b)
}

// Flush arms the deadline and then flushes the underlying writer directly. It
// must not go through a http.ResponseController built over this wrapper: that
// controller would unwrap back here and call Flush again.
func (w *deadlineResponseWriter) Flush() {
	w.arm()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap exposes the underlying writer to http.ResponseController and to any
// optional-interface lookup that walks wrappers.
func (w *deadlineResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// clearWriteDeadline removes the bound after the response. It matters on a
// keep-alive connection, where the deadline would otherwise carry into the next
// request.
func (w *deadlineResponseWriter) clearWriteDeadline() {
	_ = w.controller.SetWriteDeadline(time.Time{})
}

// handlePublicHistory answers GET /api/v1/status/{id}/history (D9.1): the
// availability document of one published resource. The window validation, the
// interval reconstruction and the fetch caps are the authenticated route's —
// the handler reuses autoHistoryDocument — and only the projection differs:
// no config_generation, no include, and results reduced to at/ok/latency_ms
// with a fixed page (D9.2, D9.3).
//
// An unpublished or unknown id is 404; a missing history store is 503; a
// malformed query or an over-wide window keeps the authenticated 400/422 bodies.
// A request over the concurrent anonymous-history cap is refused with a 503 and
// a bounded history_capacity body before the snapshot is built, because this
// route is the only history read that needs no credential (§4.4, D9.3): the
// snapshot sorts and copies the whole engine state, so it is the expensive work
// the cap protects.
//
// The route bounds its own response writes (deadlineResponseWriter,
// publicHistoryWriteTimeout) because it holds a slot through them and the daemon
// has no server-wide write timeout (the SSE stream is long-lived). The bound is
// armed at the first byte of each write, so the slot is protected against a
// stalled reader without charging the reads for it.
//
// The write bound covers responses only. A request body this handler never reads
// would be left for the server's own cleanup after the handler returns, so a
// request that declares one gets Connection: close and a bounded read deadline
// (see the top of the handler) whether it is answered 404 or 400.
func (s *Server) handlePublicHistory(w http.ResponseWriter, r *http.Request) {
	// The public switch comes first, exactly as publicSnapshot checks it, so a
	// disabled public view costs neither a slot nor a snapshot. A body does not
	// change that answer: a disabled view is 404, the same answer a route that
	// was never declared gives, whatever the request carries (§12.1, D9.1).
	//
	// A declared body is bounded before either answer is written. This route
	// takes no body and the handler never reads one, so after it returns the
	// server's cleanup is what drains the body; the write deadline cannot bound
	// that — it starts at the first response byte — and the daemon sets only
	// ReadHeaderTimeout. Connection: close says the connection will not be
	// reused, and the read deadline caps the drain, so an unfinished body cannot
	// pin the connection and its goroutine (§4.4, D9.3). The read deadline is
	// deliberately not cleared: it has to outlive the handler for the cleanup it
	// protects.
	//
	// When the daemon's outer handler already bound the request, it did so with
	// a deadline capped at the connection's remaining global budget; re-arming
	// the uncapped fresh budget here would extend that. Only a direct handler
	// caller needs this guard.
	hasBody := declaresRequestBody(r)
	if hasBody && !publicHistoryBodyBoundApplied(r) {
		w.Header().Set("Connection", "close")
		// ErrNotSupported (an in-process recorder, for example) only means this
		// connection cannot carry the bound; the answer is still written.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(PublicHistoryBodyReadTimeout))
	}
	if !s.publicStatus.Load() {
		http.NotFound(w, r)
		return
	}
	if hasBody {
		// A fixed, server-constructed message: the refusal never echoes a
		// request value.
		http.Error(w, "request body not allowed", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	resolution, err := parseHistoryResolution(q.Get("resolution"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	window, err := s.resolveHistoryRange(q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if s.history == nil {
		http.Error(w, "history unavailable", http.StatusServiceUnavailable)
		return
	}
	// The slot is taken before the snapshot. publicSnapshot sorts and copies the
	// engine's whole snapshot under its exclusive mutex, so an over-cap request
	// that snapshotted first would pay the cost it is about to be refused for.
	// Only the cheap request-shape refusals above run outside the slot.
	//
	// The slot is then held through the response write; every path below
	// releases it exactly once.
	if !s.acquirePublicHistorySlot() {
		writePublicHistoryCapacity(w)
		return
	}
	defer s.releasePublicHistorySlot()

	// Every response from here on is written through a writer that arms the
	// write deadline at the first byte of each write, so the snapshot, the reads,
	// the validation and the serialization all run before the budget starts. One
	// clear covers every path, including the ones that write nothing.
	bounded := newDeadlineResponseWriter(w, publicHistoryWriteTimeout)
	defer bounded.clearWriteDeadline()
	w = bounded

	// Whether the id is published is a fact of the snapshot, so it is resolved
	// inside the slot: a 404 may hold a slot for the handler's duration.
	//
	// The snapshot call is inlined rather than taken from publicSnapshot so its
	// failure body goes through the bounded writer like every other response the
	// handler produces; the public switch was already checked above, and the log
	// and body are unchanged.
	snap, err := s.provider.Snapshot(r.Context())
	if err != nil {
		s.log.Error("public snapshot failed", "error", err)
		http.Error(w, "status unavailable", http.StatusServiceUnavailable)
		return
	}
	kind, published := publishedResourceOf(snap, r.PathValue("id"))
	if !published {
		http.NotFound(w, r)
		return
	}

	if resolution == resolutionHourly {
		// The hourly document already carries no generation, metadata or
		// results, so the public answer is the authenticated writer's output.
		// Its rollup read runs unbounded; only the bytes it writes are bounded.
		s.writeHourlyHistory(w, r, kind, r.PathValue("id"), window)
		return
	}

	id := r.PathValue("id")
	doc, err := s.autoHistoryDocument(r.Context(), kind, id, window)
	var capErr *historyCapError
	if errors.As(err, &capErr) {
		writeWindowTooLarge(w, capErr.what, capErr.limit)
		return
	}
	if err != nil {
		http.Error(w, "history unavailable", http.StatusServiceUnavailable)
		return
	}

	publicDoc := publicHistoryDocumentOf(doc)
	if kind == model.KindMonitor {
		// The latency chart needs recent checks, so results are always present
		// for a monitor; the page is fixed so a caller cannot grow it.
		rows, err := s.historyResults(r.Context(), id, window, publicHistoryResults)
		if err != nil {
			s.logHistoryError("results", kind, id, err)
			http.Error(w, "history unavailable", http.StatusServiceUnavailable)
			return
		}
		results := make([]publicHistoryResult, 0, len(rows))
		for _, row := range rows {
			results = append(results, publicHistoryResult{
				At:        row.At,
				OK:        row.OK,
				LatencyMS: row.LatencyMS,
			})
		}
		publicDoc.Results = &results
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(publicDoc); err != nil {
		s.log.Error("write public history document", "error", err)
	}
}

// handlePublicIncidents answers GET /api/v1/status/{id}/incidents (D9.1, D9.2):
// the published resource's own incident rows, all states, newest first. The
// store performs the resource filter and the bound; the listing is not
// aggregated over a group's children, and no diagnostic field is projected.
//
// limit defaults to 50 and is capped at 200; a malformed or non-positive limit
// is 400. An unpublished or unknown id is 404, a missing incident store 503.
func (s *Server) handlePublicIncidents(w http.ResponseWriter, r *http.Request) {
	snap, ok := s.publicSnapshot(w, r)
	if !ok {
		return
	}
	limit, err := parsePublicIncidentLimit(r.URL.Query().Get("limit"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	kind, published := publishedResourceOf(snap, r.PathValue("id"))
	if !published {
		http.NotFound(w, r)
		return
	}
	if s.incidents == nil {
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}

	id := r.PathValue("id")
	rows, err := s.incidents.Incidents(r.Context(), store.IncidentFilter{
		ResourceID:   id,
		ResourceKind: kind,
		Limit:        limit,
	})
	if err != nil {
		s.log.Error("public incidents read failed", "kind", kind, "resource", id, "error", err)
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}

	now := s.now().UTC()
	doc := publicIncidentListDocument{Incidents: make([]publicIncidentDocument, 0, len(rows))}
	for _, in := range rows {
		doc.Incidents = append(doc.Incidents, publicIncidentDocumentOf(in, now))
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		s.log.Error("write public incident listing", "error", err)
	}
}

// parsePublicIncidentLimit resolves the public incident page: 50 by default,
// 400 when malformed or non-positive, and 200 when the caller asks for more. A
// malformed limit is a caller error rather than a silent default, because the
// caller would otherwise believe it received the page it asked for.
func parsePublicIncidentLimit(raw string) (int, error) {
	if raw == "" {
		return defaultPublicIncidentPage, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, errInvalidLimit
	}
	if n > maxPublicIncidentPage {
		return maxPublicIncidentPage, nil
	}
	return n, nil
}

// handlePublicStatus answers GET /api/v1/status (§12.1). It is anonymous: it
// never enters authz.Router and never resolves a Principal. When the operator
// has not enabled the public view the route does not exist, so it is 404 — the
// same answer an undeclared route gets.
//
// The projection is built from the snapshot, not from the configuration, so it
// states the same current state the authenticated document would; only the
// field set and the published filter differ.
func (s *Server) handlePublicStatus(w http.ResponseWriter, r *http.Request) {
	if !s.publicStatus.Load() {
		http.NotFound(w, r)
		return
	}
	snap, err := s.provider.Snapshot(r.Context())
	if err != nil {
		s.log.Error("public status snapshot failed", "error", err)
		http.Error(w, "status unavailable", http.StatusServiceUnavailable)
		return
	}

	doc := publicStatusDocument{
		Probe:       s.probeReport(),
		GeneratedAt: store.FormatTime(snap.GeneratedAt),
		Monitors:    make([]publicMonitorReport, 0, len(snap.Monitors)),
		Groups:      make([]publicGroupReport, 0, len(snap.Groups)),
	}

	kinds := make(map[string]model.ResourceKind, len(snap.Monitors)+len(snap.Groups))
	published := make(map[string]bool, len(snap.Monitors)+len(snap.Groups))
	for _, g := range snap.Groups {
		kinds[g.ID] = model.KindGroup
		published[g.ID] = g.Published
	}
	for _, m := range snap.Monitors {
		// Monitors win a collision, the same resolution the engine uses.
		kinds[m.ID] = model.KindMonitor
		published[m.ID] = m.Published
	}

	for _, m := range snap.Monitors {
		if !m.Published {
			continue
		}
		doc.Monitors = append(doc.Monitors, publicMonitorReport{
			ID:    m.ID,
			Name:  m.Name,
			State: string(m.State),
		})
	}
	for _, g := range snap.Groups {
		if !g.Published {
			continue
		}
		children := make([]string, 0, len(g.Children))
		withheld := 0
		for _, child := range g.Children {
			if kinds[child] == "" || !published[child] {
				withheld++
				continue
			}
			children = append(children, child)
		}
		doc.Groups = append(doc.Groups, publicGroupReport{
			ID:               g.ID,
			Name:             g.Name,
			State:            string(g.State),
			Children:         children,
			WithheldChildren: withheld,
		})
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		s.log.Error("write public status", "error", err)
	}
}

type publicBulkHistoryDocument struct {
	Window          historyWindow                    `json:"window"`
	CacheTTLSeconds int64                            `json:"cache_ttl_seconds"`
	Items           map[string]publicBulkHistoryItem `json:"items"`
}

type publicBulkHistoryItem struct {
	Resource              historyResource   `json:"resource"`
	IntervalMS            int64             `json:"interval_ms,omitempty"`
	Availability          *float64          `json:"availability"`
	CoveredSeconds        int64             `json:"covered_seconds"`
	Coverage              float64           `json:"coverage"`
	Downsampled           bool              `json:"downsampled"`
	IntervalBucketSeconds int64             `json:"interval_bucket_seconds"`
	Truncated             bool              `json:"truncated,omitempty"`
	Intervals             []historyInterval `json:"intervals"`
}

type publicHistoryCacheEntry struct {
	body      []byte
	expiresAt time.Time
}

type publicHistoryFlight struct {
	done       chan struct{}
	body       []byte
	expiresAt  time.Time
	status     int
	retryAfter string
	errBody    []byte
}

// publicHistoryCache holds pre-encoded bulk responses for the fixed preset
// windows and coalesces concurrent misses per window.
type publicHistoryCache struct {
	mu         sync.Mutex
	generation uint64
	entries    map[string]publicHistoryCacheEntry
	inflight   map[string]*publicHistoryFlight
}

func (c *publicHistoryCache) clear() {
	c.mu.Lock()
	c.generation++
	c.entries = nil
	c.inflight = nil
	c.mu.Unlock()
}

func (c *publicHistoryCache) lookupOrClaim(key string, now time.Time) (hit *publicHistoryCacheEntry, wait *publicHistoryFlight, leader *publicHistoryFlight, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[key]; ok && now.Before(entry.expiresAt) {
		copied := entry
		return &copied, nil, nil, c.generation
	}
	if flight, ok := c.inflight[key]; ok {
		return nil, flight, nil, c.generation
	}
	if c.inflight == nil {
		c.inflight = make(map[string]*publicHistoryFlight)
	}
	flight := &publicHistoryFlight{done: make(chan struct{})}
	c.inflight[key] = flight
	return nil, nil, flight, c.generation
}

func (c *publicHistoryCache) finish(key string, flight *publicHistoryFlight, gen uint64, cache bool) {
	c.mu.Lock()
	if cache && c.generation == gen && len(flight.body) > 0 {
		if c.entries == nil {
			c.entries = make(map[string]publicHistoryCacheEntry)
		}
		c.entries[key] = publicHistoryCacheEntry{body: flight.body, expiresAt: flight.expiresAt}
	}
	if c.inflight[key] == flight {
		delete(c.inflight, key)
	}
	close(flight.done)
	c.mu.Unlock()
}

func parsePublicBulkWindow(raw string) (key string, span time.Duration, ok bool) {
	switch raw {
	case "", "24h":
		return "24h", 24 * time.Hour, true
	case "1h":
		return "1h", time.Hour, true
	case "6h":
		return "6h", 6 * time.Hour, true
	case "7d":
		return "7d", 7 * 24 * time.Hour, true
	case "30d":
		return "30d", 30 * 24 * time.Hour, true
	default:
		return "", 0, false
	}
}

func (s *Server) publicStatusCacheTTL() time.Duration {
	cfg := s.currentConfig()
	if cfg == nil {
		return config.DefaultPublicStatusCacheTTL
	}
	return cfg.Access.PublicStatusCacheTTL
}

// handlePublicBulkHistory answers GET /api/v1/status/history?window=24h:
// intervals for all published resources in one bounded, TTL-cached response.
func (s *Server) handlePublicBulkHistory(w http.ResponseWriter, r *http.Request) {
	hasBody := declaresRequestBody(r)
	if hasBody && !publicHistoryBodyBoundApplied(r) {
		w.Header().Set("Connection", "close")
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(PublicHistoryBodyReadTimeout))
	}
	if !s.publicStatus.Load() {
		http.NotFound(w, r)
		return
	}
	if hasBody {
		http.Error(w, "request body not allowed", http.StatusBadRequest)
		return
	}
	windowKey, span, ok := parsePublicBulkWindow(r.URL.Query().Get("window"))
	if !ok {
		http.Error(w, "invalid window: want 1h, 6h, 24h, 7d or 30d", http.StatusBadRequest)
		return
	}
	if s.history == nil {
		http.Error(w, "history unavailable", http.StatusServiceUnavailable)
		return
	}

	bounded := newDeadlineResponseWriter(w, publicHistoryWriteTimeout)
	defer bounded.clearWriteDeadline()
	w = bounded

	ttl := s.publicStatusCacheTTL()
	if ttl <= 0 {
		if !s.acquirePublicHistorySlot() {
			writePublicHistoryCapacity(w)
			return
		}
		defer s.releasePublicHistorySlot()
		body, status, retryAfter, errBody := s.buildPublicBulkHistory(r.Context(), span, 0)
		writePublicBulkResult(w, body, status, retryAfter, errBody, "no-store")
		return
	}

	now := s.now().UTC()
	hit, wait, leader, gen := s.bulkHistory.lookupOrClaim(windowKey, now)
	if hit != nil {
		writePublicBulkResult(w, hit.body, http.StatusOK, "", nil, bulkCacheControl(hit.expiresAt, now))
		return
	}
	target := wait
	if target == nil {
		if !s.acquirePublicHistorySlot() {
			leader.status = http.StatusServiceUnavailable
			leader.retryAfter = "5"
			leader.errBody = mustJSONError(publicHistoryCapacityType, "too many concurrent history requests; retry after the indicated delay")
			s.bulkHistory.finish(windowKey, leader, gen, false)
			writePublicBulkResult(w, nil, leader.status, leader.retryAfter, leader.errBody, "no-store")
			return
		}
		// Run the shared build on a detached, bounded context so an aborted
		// leader does not fail coalesced waiters with 503.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), publicBulkHistoryBuildTimeout)
		go func() {
			defer cancel()
			leader.body, leader.status, leader.retryAfter, leader.errBody = s.buildPublicBulkHistory(ctx, span, ttl)
			cacheable := leader.status == http.StatusOK
			if cacheable {
				leader.expiresAt = s.now().UTC().Add(ttl)
			}
			// finish wakes waiters, which may immediately start another build.
			// Return capacity before publishing completion, even on failure.
			s.releasePublicHistorySlot()
			s.bulkHistory.finish(windowKey, leader, gen, cacheable)
		}()
		target = leader
	}
	select {
	case <-target.done:
		cc := "no-store"
		if target.status == http.StatusOK {
			cc = bulkCacheControl(target.expiresAt, s.now().UTC())
		}
		writePublicBulkResult(w, target.body, target.status, target.retryAfter, target.errBody, cc)
	case <-r.Context().Done():
	}
}

func bulkCacheControl(expiresAt, now time.Time) string {
	remaining := int(expiresAt.Sub(now) / time.Second)
	if remaining < 0 {
		remaining = 0
	}
	return "public, max-age=" + strconv.Itoa(remaining)
}

func mustJSONError(errType, message string) []byte {
	body, _ := json.Marshal(historyErrorDocument{Error: historyError{Type: errType, Message: message}})
	return body
}

func writePublicBulkResult(w http.ResponseWriter, body []byte, status int, retryAfter string, errBody []byte, cacheControl string) {
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	if status == http.StatusOK {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(body)
		return
	}
	if len(errBody) > 0 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write(errBody)
		return
	}
	http.Error(w, "history unavailable", status)
}

func (s *Server) buildPublicBulkHistory(ctx context.Context, span time.Duration, ttl time.Duration) (body []byte, status int, retryAfter string, errBody []byte) {
	snap, err := s.provider.Snapshot(ctx)
	if err != nil {
		s.log.Error("public bulk history snapshot failed", "error", err)
		return nil, http.StatusServiceUnavailable, "", nil
	}

	type target struct {
		kind       model.ResourceKind
		id         string
		intervalMS int64
	}
	// Monitors overwrite groups on ID collision, matching handlePublicStatus.
	byID := make(map[string]target, len(snap.Groups)+len(snap.Monitors))
	for _, g := range snap.Groups {
		if g.Published {
			byID[g.ID] = target{kind: model.KindGroup, id: g.ID}
		}
	}
	for _, m := range snap.Monitors {
		if m.Published {
			byID[m.ID] = target{kind: model.KindMonitor, id: m.ID, intervalMS: m.Interval.Milliseconds()}
		}
	}
	if len(byID) > maxPublicBulkResources {
		return nil, http.StatusUnprocessableEntity, "", mustJSONError(
			"too_many_resources",
			"published resource count exceeds bulk history limit; query per resource",
		)
	}

	to := s.now().UTC().Truncate(time.Second)
	from := to.Add(-span)
	win := history.Window{From: from, To: to}
	doc := publicBulkHistoryDocument{
		Window:          historyWindow{From: store.FormatTime(from), To: store.FormatTime(to)},
		CacheTTLSeconds: int64(ttl / time.Second),
		Items:           make(map[string]publicBulkHistoryItem, len(byID)),
	}

	for id, t := range byID {
		prev, err := s.history.LastTransitionBefore(ctx, t.kind, id, from)
		if err != nil {
			s.logHistoryError("last transition", t.kind, id, err)
			return nil, http.StatusServiceUnavailable, "", nil
		}
		rows, err := s.history.TransitionsBetween(ctx, t.kind, id, from, to, maxHistoryTransitions)
		if err != nil {
			s.logHistoryError("transitions", t.kind, id, err)
			return nil, http.StatusServiceUnavailable, "", nil
		}
		if len(rows) >= maxHistoryTransitions {
			doc.Items[id] = publicBulkHistoryItem{
				Resource:   historyResource{ID: id, Kind: string(t.kind)},
				IntervalMS: t.intervalMS,
				Truncated:  true,
				Intervals:  []historyInterval{},
			}
			continue
		}
		sortTransitions(rows)
		summary := history.FromTransitions(prev, rows, nil, win)
		intervals := make([]historyInterval, 0, len(summary.Intervals))
		for _, iv := range summary.Intervals {
			intervals = append(intervals, historyInterval{
				State: string(iv.State),
				From:  store.FormatTime(iv.From),
				To:    store.FormatTime(iv.To),
			})
		}
		doc.Items[id] = publicBulkHistoryItem{
			Resource:              historyResource{ID: id, Kind: string(t.kind)},
			IntervalMS:            t.intervalMS,
			Availability:          summary.Availability,
			CoveredSeconds:        summary.CoveredSeconds,
			Coverage:              summary.Coverage,
			Downsampled:           summary.Downsampled,
			IntervalBucketSeconds: summary.IntervalBucketSeconds,
			Intervals:             intervals,
		}
	}

	encoded, err := json.Marshal(doc)
	if err != nil {
		s.log.Error("encode public bulk history", "error", err)
		return nil, http.StatusServiceUnavailable, "", nil
	}
	return encoded, http.StatusOK, "", nil
}
