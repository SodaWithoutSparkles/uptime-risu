// Package api implements the daemon's REST interface (§10): the current-state
// snapshot (GET /api/v1/state, §10.2), bounded historical availability queries
// (GET /api/v1/history, §8.3.1) and the replayable SSE event stream
// (GET /api/v1/events, §10.3). Phase 4 adds the incident listing, detail and
// acknowledgement routes plus the silence create/list/delete routes (§9.1,
// §10.2). Phase 6 adds bearer authentication, per-resource projection filtering
// and the anonymous public status route (§11.4, §12.1).
//
// Every protected route is registered through authz.Router, which declares the
// permissions it requires and checks every one of them through the injected
// Authorizer before the handler runs (D25, §14.2). A route that declares nothing
// cannot exist, so a missing authorization check is a failing test when the
// handler is written rather than a Phase 6 retrofit. Handler wraps the router in
// authz.RequireAuthentication, so a request reaches a handler only after both
// authentication and the route's permission checks.
package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// Route patterns. The pattern carries the method, so the mux refuses a POST
// with 405 without reaching a handler, and the version prefix is part of the
// route rather than a header (§10.1).
const (
	statePath   = "GET /api/v1/state"
	historyPath = "GET /api/v1/history"
	eventsPath  = "GET /api/v1/events"

	// statusPath is the anonymous public status route (§12.1). It is served by
	// Handler, never through authz.Router: an anonymous caller is not a
	// Principal and must not pass a permission check.
	statusPath = "GET /api/v1/status"
	// statusBulkHistoryPath serves bounded, TTL-cached intervals for all
	// published resources in one request. It is strictly more specific than
	// statusDetailPath in Go's ServeMux.
	statusBulkHistoryPath = "GET /api/v1/status/history"
	// The anonymous public drill-down routes (D9.1). They are siblings of
	// statusPath and are served by Handler for the same reason: no Principal,
	// no permission check, no 401 — an unavailable route is always 404.
	statusDetailPath    = "GET /api/v1/status/{id}"
	statusHistoryPath   = "GET /api/v1/status/{id}/history"
	statusIncidentsPath = "GET /api/v1/status/{id}/incidents"

	// pushPath is the heartbeat ingest route (§5.2, §10.1). Both methods are
	// registered on the outer mux by Handler, never through authz.Router: the
	// push token is a per-monitor capability, not a Principal, and a route
	// that declares no permission cannot be added to authz.Router at all.
	pushPath     = "/api/v1/push/{id}"
	pushGetPath  = "GET " + pushPath
	pushPostPath = "POST " + pushPath

	// The Phase 4 incident and silence routes. The method is part of the
	// pattern, and every pattern carries a path variable only where the
	// handler reads it with r.PathValue (Go 1.22+ ServeMux).
	incidentsPath     = "GET /api/v1/incidents"
	incidentPath      = "GET /api/v1/incidents/{id}"
	incidentAckPath   = "POST /api/v1/incidents/{id}/acknowledge"
	silenceCreatePath = "POST /api/v1/alerts/silence"
	silencesPath      = "GET /api/v1/alerts/silences"
	silenceDeletePath = "DELETE /api/v1/alerts/silences/{id}"

	// The resource listing and detail routes (§10.2). Each detail route reads
	// its identifier with r.PathValue, so the pattern carries the path
	// variable.
	monitorsPath = "GET /api/v1/monitors"
	monitorPath  = "GET /api/v1/monitors/{id}"
	groupsPath   = "GET /api/v1/groups"
	groupPath    = "GET /api/v1/groups/{id}"

	// warningsPath serves the active configuration's environmental warnings,
	// suppressed ones included (§4.3, §10.2).
	warningsPath = "GET /api/v1/warnings"
)

// SnapshotProvider is what the API needs from the engine: the current state of
// every configured resource (§10.2). It is an interface so a handler test can
// serve a fixed document without a database, and so the history and event
// handlers can resolve a resource's existence from the same document the
// snapshot route serves.
type SnapshotProvider interface {
	Snapshot(ctx context.Context) (engine.Snapshot, error)
}

// ScopeProvider resolves the authenticated principal's resource visibility
// (§11.4). authz.Resolver and authz.Swapper satisfy it; the API filters every
// projection with the returned Scope.
type ScopeProvider interface {
	Scope(ctx context.Context, p authz.Principal) (authz.Scope, error)
}

// PushRecorder records one inbound heartbeat of a push monitor (§5.2). The
// engine satisfies it; the interface exists so the ingest route can be tested
// without a database and so a partial deployment answers 503 rather than
// panicking.
//
// accepted is false, with a nil error, when the id is not an enabled push
// monitor; the caller maps that to 404 exactly as it maps its own lookup miss,
// because §10.1 does not let a caller distinguish the two.
type PushRecorder interface {
	RecordPush(ctx context.Context, monitorID string, ok bool, metadata map[string]any, at time.Time) (bool, error)
}

// WarningsProvider is what the API needs from the engine for
// GET /api/v1/warnings (§4.3, §10.2): the environmental warnings of the
// configuration currently applied, including suppressed ones. It is an
// interface so a handler test can serve a fixed list, and so a partial
// deployment answers 503 rather than panicking.
type WarningsProvider interface {
	Warnings() []config.Diagnostic
}

// TransitionReader is the durable transition log as the SSE handler needs it
// (§10.3): a bounded replay after a Last-Event-ID, the oldest retained ID, and
// the durable replay floor, which is what tells the handler that retention has
// removed the gap the client asked for. store.DB satisfies it.
type TransitionReader interface {
	// TransitionsAfter returns the transitions with an id greater than afterID,
	// oldest first, at most limit of them.
	TransitionsAfter(ctx context.Context, afterID int64, limit int) ([]model.Transition, error)
	// OldestTransitionID reports the smallest retained transitions.id, and
	// false when the table is empty. MIN(id) alone cannot detect the holes
	// anchor-preserving retention creates — the oldest row can survive at or
	// below the cursor while an interior event is gone — so callers must also
	// consult ReplayFloor.
	OldestTransitionID(ctx context.Context) (int64, bool, error)
	// HighestIssuedTransitionID reports the highest transitions.id ever
	// issued (SQLite's AUTOINCREMENT high-water mark), or 0 when the table has
	// never been written. A cursor above it refers to events this database
	// does not have — the state left by restoring an older backup — so the
	// handler must resync and continue from the head instead of skipping the
	// ids issued after the restore. MAX(id) cannot answer this: retention or
	// an empty log lowers it below the ids that were issued.
	HighestIssuedTransitionID(ctx context.Context) (int64, error)
	// ReplayFloor reports the highest transitions.id retention has ever
	// deleted, and false when nothing has been pruned. Every id at or below
	// the floor is unreplayable; every id above it is retained, so a cursor at
	// or above the floor can be replayed exactly and a cursor below it must be
	// answered with resync.
	ReplayFloor(ctx context.Context) (int64, bool, error)
}

// HistoryReader is the store reads a history query composes into one §8.3.1
// summary. store.DB satisfies it.
//
// The reads are frozen by the Phase 3 action plan; the API fetches and
// projects, and every computation — interval reconstruction, coverage,
// max_observation_gap — lives in internal/history. Rollups is the Phase 7
// additive warm-tier read (D-RUP): it answers resolution=hourly and never
// participates in the interval reconstruction.
type HistoryReader interface {
	// LastTransitionBefore returns the last transition of the resource strictly
	// before at, or nil when there is none. It is what gives the window's
	// opening segment its state (§8.2: the interval table is an optimisation,
	// never the only copy).
	LastTransitionBefore(ctx context.Context, kind model.ResourceKind, id string, at time.Time) (*model.Transition, error)
	// TransitionsBetween returns the resource's transitions inside the window,
	// bounded by limit.
	TransitionsBetween(ctx context.Context, kind model.ResourceKind, id string, from, to time.Time, limit int) ([]model.Transition, error)
	// ObservationsBetween returns the execution times of a monitor's check
	// results inside the window, bounded by limit. Group evaluations are not
	// persisted as results, so a group's observations are its transition
	// timestamps instead (§8.3.1).
	ObservationsBetween(ctx context.Context, monitorID string, from, to time.Time, limit int) ([]time.Time, error)
	// ResultsBetween returns the monitor's check results inside [from, to],
	// newest first, bounded by limit. It backs the optional include=results
	// projection of §12.1: the read is window-scoped and bounded, so the
	// projection can never load more rows than the window actually holds.
	ResultsBetween(ctx context.Context, monitorID string, from, to time.Time, limit int) ([]store.CheckResult, error)
	// Rollups returns the resource's warm buckets whose bucket_start is in
	// [from, to), oldest first, bounded by limit. It backs resolution=hourly
	// (D-RUP) and is empty when the warm tier has no rows for the window.
	Rollups(ctx context.Context, kind model.ResourceKind, id string, from, to time.Time, limit int) ([]store.Rollup, error)
}

// Deps is everything the API server is built from. Provider, Authorizer,
// Authenticator and Access are required; every other field is optional and its
// absence has a documented behaviour rather than a panic, so a partial
// deployment degrades into one unavailable endpoint instead of a daemon that
// will not start.
type Deps struct {
	// Provider supplies the §10.2 snapshot. Required: it is the route that
	// exists in every phase, and a nil provider would panic on the first
	// request.
	Provider SnapshotProvider
	// Authorizer performs the per-route permission checks (D25, §11.3).
	// Required: a nil Authorizer would be a fail-open hole of exactly the kind
	// deny-by-default exists to prevent.
	Authorizer authz.Authorizer
	// Authenticator validates the bearer token for every protected route
	// (§11.5). Required: without it Handler could not tell an authenticated
	// caller from an anonymous one, so the whole API would fail open.
	Authenticator authz.Authenticator
	// Access resolves the principal's resource visibility for the projection
	// filters (§11.4). Required: a nil provider would show every resource.
	Access ScopeProvider
	// PublicStatus enables the anonymous GET /api/v1/status route (§12.1).
	// false means the route does not exist (404).
	PublicStatus bool
	// Bus is the commit-driven transition fan-out the SSE route subscribes to
	// (§10.3). nil means /api/v1/events answers 503: the bus is the only live
	// source, and a stream that can never deliver an event is worse than an
	// honest 503.
	Bus *bus.Bus
	// MaxSSESubscribers caps concurrent SSE streams. Zero means the default.
	MaxSSESubscribers int
	// MaxPublicHistory caps concurrent anonymous history requests
	// (GET /api/v1/status/{id}/history). Zero means the default. Each request
	// can hold a 90-day window's transitions and observations in memory, so an
	// unbounded number of them is a memory-exhaustion surface on the one history
	// route that needs no credential (§4.4, D9.3). The authenticated history
	// route is not capped.
	MaxPublicHistory int
	// Transitions is the durable log SSE replay reads (§10.3). nil means
	// /api/v1/events answers 503, for the same reason as a nil Bus.
	Transitions TransitionReader
	// History backs /api/v1/history (§8.3.1). nil means the route answers 503.
	History HistoryReader
	// Incidents backs /api/v1/incidents and its detail/acknowledge routes
	// (§9.1, §10.2). nil means those routes answer 503.
	Incidents IncidentStore
	// Silences backs /api/v1/alerts/silence and /api/v1/alerts/silences
	// (§9.1, §10.2). nil means those routes answer 503.
	Silences SilenceStore
	// Push records heartbeat ingest for GET|POST /api/v1/push/{id} (§5.2,
	// §10.1). nil means the route answers 503: a heartbeat that cannot reach
	// an engine is better refused than silently accepted.
	Push PushRecorder
	// Warnings supplies the active configuration's environmental warnings for
	// GET /api/v1/warnings (§4.3, §10.2). nil means the route answers 503:
	// an empty listing would falsely claim a clean configuration.
	Warnings WarningsProvider
	// Config is the resolved configuration, used for the two presentation
	// values the engine snapshot deliberately does not carry: the probe name
	// (D17) and each group's configured quorum threshold (§12.1; §10.2's group
	// field list does not include it). nil falls back to probe "local" and, for
	// a QUORUM or WEIGHTED group, a reported threshold of 0; ALL and ANY
	// thresholds are derived from the group's enabled children and are correct
	// either way.
	Config *config.Config
	// Log receives bounded operational diagnostics. nil logs nothing.
	Log *slog.Logger
}

// Server serves the versioned API. Construct it with New; the zero value is not
// usable.
type Server struct {
	provider   SnapshotProvider
	authorizer authz.Authorizer
	authn      authz.Authenticator
	access     ScopeProvider
	// publicStatus is the live public-view switch. A config reload can flip it,
	// so it is atomic rather than a construction-time copy: the status handler
	// reads it once per request (§12.1).
	publicStatus atomic.Bool
	transitions  TransitionReader
	history      HistoryReader
	incidents    IncidentStore
	silences     SilenceStore
	push         PushRecorder
	warnings     WarningsProvider
	bus          *bus.Bus
	// maxSSESubscribers caps concurrent SSE streams. It is resolved in New, so
	// it is never zero on a constructed Server.
	maxSSESubscribers int
	// sseSubscribers counts the streams currently holding a slot. Acquire and
	// release are atomic so two connections cannot both pass the cap check.
	sseSubscribers atomic.Int64
	// maxPublicHistory caps concurrent anonymous history requests. It is
	// resolved in New, so it is never zero on a constructed Server.
	maxPublicHistory int
	// publicHistoryInflight counts the anonymous history requests currently
	// holding a slot. Acquire and release are atomic so two requests cannot both
	// pass the cap check.
	publicHistoryInflight atomic.Int64
	// bulkHistory caches serialized GET /api/v1/status/history responses.
	bulkHistory publicHistoryCache
	// cfg is the live resolved configuration. Phase 7 reload replaces it while
	// requests are in flight, so every read goes through currentConfig and the
	// pointer is stored atomically (§10.2, D17).
	cfg    atomic.Pointer[config.Config]
	log    *slog.Logger
	router *authz.Router

	// now supplies the query defaults /api/v1/history resolves when the caller
	// omits from or to. It is a field so a test can pin the window.
	now func() time.Time
	// heartbeat is the SSE keepalive interval (§10.3). It is a field so a test
	// can assert the frame without sleeping for the production 15s.
	heartbeat time.Duration
	// afterSubscribe runs once in handleEvents after the live subscription is
	// taken and before the drop baseline is established. It is a test seam: it
	// makes the Subscribe-to-baseline window reachable deterministically, so a
	// test can prove a drop inside that window still forces a resync.
	afterSubscribe func()
}

// New builds the API server. Deps.Provider, Deps.Authorizer, Deps.Authenticator
// and Deps.Access are required: a nil provider would panic on the first request,
// a nil Authorizer or ScopeProvider would be a fail-open hole (D25, §11.4), and
// a nil Authenticator could not tell a caller from an anonymous one, so all four
// are rejected at construction rather than at request time.
func New(deps Deps) *Server {
	if deps.Provider == nil {
		panic("api: New called with a nil SnapshotProvider")
	}
	if deps.Authorizer == nil {
		panic("api: New called with a nil Authorizer: deny-by-default must never be absent (D25)")
	}
	if deps.Authenticator == nil {
		panic("api: New called with a nil Authenticator: every protected route requires an authenticated caller (§11.5)")
	}
	if deps.Access == nil {
		panic("api: New called with a nil ScopeProvider: per-resource filtering must never be absent (§11.4)")
	}
	log := deps.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	maxSSESubscribers := deps.MaxSSESubscribers
	if maxSSESubscribers <= 0 {
		maxSSESubscribers = defaultMaxSSESubscribers
	}
	maxPublicHistory := deps.MaxPublicHistory
	if maxPublicHistory <= 0 {
		maxPublicHistory = defaultMaxPublicHistory
	}

	s := &Server{
		provider:          deps.Provider,
		authorizer:        deps.Authorizer,
		authn:             deps.Authenticator,
		access:            deps.Access,
		transitions:       deps.Transitions,
		history:           deps.History,
		incidents:         deps.Incidents,
		silences:          deps.Silences,
		push:              deps.Push,
		warnings:          deps.Warnings,
		bus:               deps.Bus,
		maxSSESubscribers: maxSSESubscribers,
		maxPublicHistory:  maxPublicHistory,
		log:               log,
		now:               time.Now,
		heartbeat:         defaultHeartbeat,
	}
	s.cfg.Store(deps.Config)
	s.publicStatus.Store(deps.PublicStatus)
	s.router = authz.NewRouter(deps.Authorizer)
	s.register()
	return s
}

// currentConfig returns the live configuration, or nil when none was supplied.
// Callers must treat the result as read-only: a reload may replace the pointer
// but never mutates the configuration a request is already holding.
func (s *Server) currentConfig() *config.Config { return s.cfg.Load() }

// SetConfig replaces the configuration the handlers read. A config reload calls
// it on the live server; the swap is atomic, so an in-flight request reads
// either the old or the new configuration, never a torn one.
func (s *Server) SetConfig(cfg *config.Config) {
	s.cfg.Store(cfg)
	// Clear cached public bulk history so unpublished changes and TTL edits take effect immediately.
	s.bulkHistory.clear()
}

// SetPublicStatus enables or disables the anonymous GET /api/v1/status route at
// request time. A config reload calls it on the live server; the next request
// observes the new value.
func (s *Server) SetPublicStatus(enabled bool) {
	s.publicStatus.Store(enabled)
	s.bulkHistory.clear()
}

// Handler returns the complete HTTP surface: the anonymous public status and
// drill-down routes, the token-authenticated push ingest route, plus the
// authenticated and authorized API.
//
// The public routes are registered before the /api/v1/ prefix and are never
// wrapped in authz.RequireAuthentication: an anonymous status document is not a
// Principal and must not enter authz.Router (§12.1, D25). The push route is
// likewise outside the router, but it authenticates itself with the monitor's
// push token (§5.2, §10.1). Every other /api/v1/ request goes through
// authentication first and then through the permission checks the router
// declares. Router remains available for tests and for any caller that wants the
// protected surface alone.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(statusPath, s.handlePublicStatus)
	mux.HandleFunc(statusBulkHistoryPath, s.handlePublicBulkHistory)
	// The public drill-down routes are anonymous and published-only (D9.1).
	// They sit beside the status route, before the /api/v1/ prefix, so they can
	// never be answered by authentication (401) or authorization (403).
	mux.HandleFunc(statusDetailPath, s.handlePublicResource)
	mux.HandleFunc(statusHistoryPath, s.handlePublicHistory)
	mux.HandleFunc(statusIncidentsPath, s.handlePublicIncidents)
	// Both push method patterns are registered here, not in register(): the
	// route is authenticated by the monitor's push token rather than by a
	// Principal, so it must never enter authz.Router or pass through
	// authz.RequireAuthentication. ServeMux prefers these longer patterns over
	// the /api/v1/ prefix, which is what keeps the token route out of the
	// principal path by construction (§5.2, §10.1).
	mux.HandleFunc(pushGetPath, s.handlePush)
	mux.HandleFunc(pushPostPath, s.handlePush)
	// The method-less pattern is the 405 fallback. Without it, an unlisted
	// method would match the /api/v1/ prefix and be answered 404 by the router
	// instead of the 405 §10.1 requires. The two method patterns above are
	// strictly more specific, so GET and POST still reach the handler through
	// them, and only the remaining methods fall through here.
	mux.HandleFunc(pushPath, s.handlePush)
	mux.Handle("/api/v1/", authz.RequireAuthentication(s.authn, s.router))
	// The CORS wrapper sits outside the routes so its Vary/Allow-Origin headers
	// are set before any handler (including the streaming SSE route) writes the
	// status line, and so a preflight is answered before authentication (§4.5).
	//
	// The body bound sits outside CORS because OPTIONS never reaches the mux:
	// the preflight, and an unauthenticated POST on the anonymous history path,
	// would otherwise answer a declared body with no read deadline and leave it
	// to the server's HTTP/1 cleanup (§4.4, D9.3). It carries no read timeout
	// because the server's configuration is not this package's: a direct handler
	// user gets the fresh 5s budget, while the daemon's outer router applies the
	// same bound with the resolved timeout, so the request arrives already
	// bounded and this layer leaves it alone.
	return WithPublicHistoryBodyBound(s.withCORS(mux), 0)
}

// Router returns the server's registration entry point: the request handler the
// daemon serves, with every route already wrapped in its permission check
// (§14.2, D25). There is no second handler to serve.
func (s *Server) Router() *authz.Router { return s.router }

// requestScope resolves the current request's visibility. A request that did not
// pass authentication (for example, one served directly through Router by a
// test) is the zero Principal, which every real ScopeProvider resolves to an
// empty scope: an absent principal sees nothing.
func (s *Server) requestScope(ctx context.Context) (authz.Scope, error) {
	p, _ := authz.PrincipalFrom(ctx)
	return s.access.Scope(ctx, p)
}

// register declares every route with the permission set it requires. It is the
// only place a route is added, and every route goes through authz.Router
// (§14.2).
//
// The snapshot document contains both monitor rows and the group rows they
// belong to, so the route-level gate requires BOTH monitor.read and group.read
// (§11.3). All declared permissions must be granted: a caller holding only
// monitor.read is denied rather than served a document containing group data.
// Phase 6 adds per-resource filtering (§11.4) on top of this gate, so a caller
// authorized for some groups sees only those groups; the route gate is the
// floor, not the whole policy.
//
// The history route adds monitor.history.read: it is the permission §11.3 names
// for availability queries, and it is declared alongside the read permissions
// because the same document carries both. The event route streams transitions
// of both resource kinds, so it declares both read permissions.
// eventsPermissions is the declared permission set of the SSE route. It is a
// package value because the route must re-run exactly the same checks on every
// heartbeat, not a drifting copy (§11.6).
var eventsPermissions = []authz.Permission{authz.PermMonitorRead, authz.PermGroupRead}

func (s *Server) register() {
	s.router.HandleFunc(statePath, s.handleState, authz.PermMonitorRead, authz.PermGroupRead)
	s.router.HandleFunc(historyPath, s.handleHistory,
		authz.PermMonitorRead, authz.PermMonitorHistoryRead, authz.PermGroupRead)
	s.router.HandleFunc(eventsPath, s.handleEvents, eventsPermissions...)

	// Incident detail is readable with incident.read. Acknowledging both
	// updates an incident and returns its document, so it requires
	// incident.read AND incident.acknowledge (§11.3); a principal holding only
	// one of them is denied rather than partially served.
	s.router.HandleFunc(incidentsPath, s.handleIncidents, authz.PermIncidentRead)
	s.router.HandleFunc(incidentPath, s.handleIncident, authz.PermIncidentRead)
	s.router.HandleFunc(incidentAckPath, s.handleIncidentAcknowledge,
		authz.PermIncidentRead, authz.PermIncidentAcknowledge)
	// Silences are operational: listing, creating and deleting all sit behind
	// the one alert.silence capability.
	s.router.HandleFunc(silenceCreatePath, s.handleCreateSilence, authz.PermAlertSilence)
	s.router.HandleFunc(silencesPath, s.handleSilences, authz.PermAlertSilence)
	s.router.HandleFunc(silenceDeletePath, s.handleDeleteSilence, authz.PermAlertSilence)

	// The resource listings and details are read-only views of the same
	// per-resource data as the snapshot, so each declares the read permission
	// of its own kind (§11.3). Scope filtering happens in the handler; the
	// route gate is the floor, not the whole policy (§11.4).
	s.router.HandleFunc(monitorsPath, s.handleMonitors, authz.PermMonitorRead)
	s.router.HandleFunc(monitorPath, s.handleMonitor, authz.PermMonitorRead)
	s.router.HandleFunc(groupsPath, s.handleGroups, authz.PermGroupRead)
	s.router.HandleFunc(groupPath, s.handleGroup, authz.PermGroupRead)

	// Warnings describe the node's configuration, not a resource, so the route
	// is gated by its own capability and the handler does not scope-filter
	// (§11.3).
	s.router.HandleFunc(warningsPath, s.handleWarnings, authz.PermWarningsRead)
}

// handleState answers GET /api/v1/state with the snapshot document of §10.2.
//
// A provider failure is logged with its cause and answered generically: the
// caller learns that the snapshot is unavailable and nothing about the daemon's
// internals or the resources it holds (§10.1 bounded errors, §13).
func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("state scope failed", "error", err)
		http.Error(w, "snapshot unavailable", http.StatusServiceUnavailable)
		return
	}
	snapshot, err := s.provider.Snapshot(r.Context())
	if err != nil {
		s.log.Error("state snapshot failed", "error", err)
		http.Error(w, "snapshot unavailable", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// The document is bounded: one entry per configured resource, no
	// unbounded strings (§3.1, §13). A status-only principal receives the
	// reduced projection (§12.1); every other principal receives the filtered
	// full document (§11.4).
	var doc any = s.snapshotDocumentFor(snapshot, scope)
	if scope.StatusOnly {
		doc = s.statusOnly(snapshot, scope)
	}
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		// The status line and the body are already on the wire, so this can
		// only be reported.
		s.log.Error("write state snapshot", "error", err)
	}
}
