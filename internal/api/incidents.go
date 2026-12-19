package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

const (
	// defaultIncidentPage is the page size a caller that omits limit gets
	// (§10.2). maxIncidentPage is the hard bound every list enforces, because an
	// unbounded incident listing is exactly the query §8.4 forbids.
	defaultIncidentPage = 100
	maxIncidentPage     = 1000

	// maxSilenceDuration bounds one silence: 90 days is long enough to cover a
	// maintenance window and short enough that a forgotten silence expires.
	maxSilenceDuration = 90 * 24 * time.Hour
	// maxSilenceReason is the byte bound on a silence reason (§13: bounded
	// diagnostics). It is bytes rather than runes so the stored value has a
	// fixed upper bound regardless of encoding.
	maxSilenceReason = 200
	// maxSilenceBody bounds the POST body before it is decoded. The document is
	// a handful of short fields; anything larger is not a silence request.
	maxSilenceBody = 8 << 10
)

// The bounded 400 causes. They are fixed strings, never caller input (§10.1:
// consistent, bounded error responses). Timestamp and kind rejections reuse the
// history route's errors so one wire vocabulary names the same fault.
var (
	errInvalidIncidentState = errors.New("invalid state: want open or resolved")
	errInvalidLimit         = errors.New("invalid limit: want a positive integer")
	errInvalidIncidentID    = errors.New("invalid id: want a positive integer")
	errInvalidActive        = errors.New("invalid active: want a boolean")
	errInvalidSilence       = errors.New("exactly one of until or duration is required")
	errInvalidDuration      = errors.New("invalid duration: want a positive duration up to 90 days")
	errSilenceOutOfRange    = errors.New("silence deadline exceeds 9999-12-31T23:59:59Z")
	errReasonTooLong        = errors.New("reason exceeds 200 bytes")
	errInvalidBody          = errors.New("invalid request body")
)

// IncidentStore is the incident surface the API needs (§9.1, §10.2).
// store.DB satisfies it; nil in Deps means the incident routes answer 503.
type IncidentStore interface {
	Incidents(ctx context.Context, f store.IncidentFilter) ([]store.Incident, error)
	IncidentByID(ctx context.Context, id int64) (*store.Incident, error)
	AcknowledgeIncident(ctx context.Context, id int64, at time.Time) (*store.Incident, error)
}

// SilenceStore is the silence surface the API needs (§9.1, §10.2). store.DB
// satisfies it; nil in Deps means the silence routes answer 503.
type SilenceStore interface {
	CreateSilence(ctx context.Context, s store.Silence) (int64, error)
	// SilencesPage is the lifecycle listing. Its filter carries the caller's
	// visibility set, so the store applies it in SQL before LIMIT and no
	// inaccessible newer row consumes a visible caller's page (§10.2, D11.5).
	SilencesPage(ctx context.Context, f store.SilenceFilter) ([]store.Silence, error)
	// SilenceByID returns one silence, or (nil, nil) when no row has that id.
	// Delete uses it to learn the covered resource before touching the row:
	// an invisible or absent silence must be a 404 with no deletion (§11.4).
	SilenceByID(ctx context.Context, id int64) (*store.Silence, error)
	DeleteSilence(ctx context.Context, id int64) error
}

// incidentDocument is one incident on the wire. The keys are fixed and
// snake_case: the panel and the CLI both read this shape, so a rename in
// store.Incident must not silently rename a published key.
type incidentDocument struct {
	ID       int64            `json:"id"`
	Resource incidentResource `json:"resource"`
	OpenedAt string           `json:"opened_at"`
	// ResolvedAt and AcknowledgedAt are null while unset; a zero timestamp
	// would name an event that never happened (§10.1).
	ResolvedAt     *string `json:"resolved_at"`
	AcknowledgedAt *string `json:"acknowledged_at"`
	ResultClass    string  `json:"result_class"`
	Class          string  `json:"class"`
	Cause          string  `json:"cause"`
	// DurationSeconds is the failure period: resolved_at - opened_at for a
	// closed incident, and the elapsed time so far for an open one.
	DurationSeconds int64 `json:"duration_seconds"`
	Open            bool  `json:"open"`
}

// incidentResource identifies the resource an incident or silence covers: a
// stable id plus the kind that disambiguates the monitor and group id spaces
// (§4.4).
type incidentResource struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// incidentListDocument is the bounded incident listing (§10.2).
type incidentListDocument struct {
	Incidents []incidentDocument `json:"incidents"`
}

// silenceDocument is one silence on the wire (§10.2).
type silenceDocument struct {
	ID       int64            `json:"id"`
	Resource incidentResource `json:"resource"`
	// CreatedAt is RFC 3339 UTC. Until is the exclusive end of the silence:
	// at exactly until the silence is no longer active (§9.1).
	CreatedAt string `json:"created_at"`
	Until     string `json:"until"`
	Reason    string `json:"reason"`
	// Active reports whether the silence still suppresses delivery at the
	// server's current time.
	Active bool `json:"active"`
}

// silenceListDocument is the bounded silence listing (§10.2).
type silenceListDocument struct {
	Silences []silenceDocument `json:"silences"`
}

// silenceRequest is the POST /api/v1/alerts/silence body. Until and Duration
// are pointers so "absent" and "the zero value" stay distinguishable: exactly
// one of them is required.
type silenceRequest struct {
	Resource string  `json:"resource"`
	Kind     string  `json:"kind"`
	Until    *string `json:"until"`
	Duration *string `json:"duration"`
	Reason   string  `json:"reason"`
}

// visibleRefs projects a scope's resource set for the store's visibility
// clause (D11.5). The result is always non-nil and sorted, so the query is
// deterministic: the store reads a non-nil empty set as "nothing is visible".
func visibleRefs(scope authz.Scope) []model.ResourceRef {
	refs := make([]model.ResourceRef, 0, len(scope.Resources))
	for ref := range scope.Resources {
		refs = append(refs, model.ResourceRef{Kind: ref.Kind, ID: ref.ID})
	}
	slices.SortFunc(refs, func(a, b model.ResourceRef) int {
		if a.Kind != b.Kind {
			return strings.Compare(string(a.Kind), string(b.Kind))
		}
		return strings.Compare(a.ID, b.ID)
	})
	return refs
}

// handleIncidents answers GET /api/v1/incidents (§10.2): a bounded, filtered
// listing, newest opened first.
//
// A malformed filter is 400. A store fault is logged and answered generically
// with 503: the caller learns that the listing is unavailable, never why
// (§10.1, §13).
func (s *Server) handleIncidents(w http.ResponseWriter, r *http.Request) {
	if s.incidents == nil {
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("incidents scope failed", "error", err)
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}

	q := r.URL.Query()
	var f store.IncidentFilter
	if id := q.Get("resource"); id != "" {
		f.ResourceID = id
	}
	if rawKind := q.Get("kind"); rawKind != "" {
		kind, ok := parseResourceKind(rawKind)
		if !ok {
			http.Error(w, errInvalidKind.Error(), http.StatusBadRequest)
			return
		}
		f.ResourceKind = kind
	}
	switch state := q.Get("state"); state {
	case "":
	case "open":
		f.OpenOnly = true
	case "resolved":
		// The filter is applied in SQL, before LIMIT: post-filtering a bounded
		// page would let open incidents hide resolved ones (§10.2).
		f.ResolvedOnly = true
	default:
		http.Error(w, errInvalidIncidentState.Error(), http.StatusBadRequest)
		return
	}
	from, err := parseOptionalQueryTime(q.Get("from"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	to, err := parseOptionalQueryTime(q.Get("to"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.From, f.To = from, to

	limit, err := parseListLimit(q.Get("limit"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.Limit = limit

	// Visibility is part of the query, before LIMIT (D11.5): the store page is
	// already visible-only, so the response is exactly that page. An
	// inaccessible row is absent from the document — even its id and
	// timestamps (§11.4) — and no longer consumes the caller's page.
	f.AllVisible = scope.All
	if !scope.All {
		f.Visible = visibleRefs(scope)
	}
	rows, err := s.incidents.Incidents(r.Context(), f)
	if err != nil {
		s.log.Error("list incidents failed", "error", err)
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}

	now := s.now().UTC()
	doc := incidentListDocument{Incidents: make([]incidentDocument, 0, len(rows))}
	for _, in := range rows {
		doc.Incidents = append(doc.Incidents, incidentDocumentOf(in, now))
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		s.log.Error("write incident listing", "error", err)
	}
}

// handleIncident answers GET /api/v1/incidents/{id} (§10.2). An id that is not
// a positive integer is 400; an id nobody recorded is 404.
func (s *Server) handleIncident(w http.ResponseWriter, r *http.Request) {
	if s.incidents == nil {
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("incident scope failed", "error", err)
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}

	in, err := s.incidents.IncidentByID(r.Context(), id)
	if errors.Is(err, store.ErrIncidentNotFound) {
		http.Error(w, "unknown incident", http.StatusNotFound)
		return
	}
	if err != nil {
		s.log.Error("read incident failed", "id", id, "error", err)
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}
	// A denial is a 404, never a 403: confirming that the incident exists is
	// itself a disclosure (§11.4, §13).
	if !scope.Contains(in.ResourceKind, in.ResourceID) {
		http.Error(w, "unknown incident", http.StatusNotFound)
		return
	}
	s.writeIncident(w, in)
}

// handleIncidentAcknowledge answers POST /api/v1/incidents/{id}/acknowledge
// (§10.2). The store call is idempotent and keeps the first acknowledgement
// time; the updated incident is returned, so the caller sees the timestamp that
// won rather than the one it sent.
//
// The route requires both incident.read and incident.acknowledge: the response
// is an incident document, so acknowledging is not a permission substitute for
// reading one (§11.3).
func (s *Server) handleIncidentAcknowledge(w http.ResponseWriter, r *http.Request) {
	if s.incidents == nil {
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("incident scope failed", "error", err)
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}

	// Visibility is checked before the mutation: acknowledging an incident the
	// caller may not see must be a 404 and must not change the row (§11.4).
	existing, err := s.incidents.IncidentByID(r.Context(), id)
	if errors.Is(err, store.ErrIncidentNotFound) {
		http.Error(w, "unknown incident", http.StatusNotFound)
		return
	}
	if err != nil {
		s.log.Error("read incident failed", "id", id, "error", err)
		http.Error(w, "incidents unavailable", http.StatusServiceUnavailable)
		return
	}
	if !scope.Contains(existing.ResourceKind, existing.ResourceID) {
		http.Error(w, "unknown incident", http.StatusNotFound)
		return
	}

	in, err := s.incidents.AcknowledgeIncident(r.Context(), id, s.now().UTC())
	if errors.Is(err, store.ErrIncidentNotFound) {
		http.Error(w, "unknown incident", http.StatusNotFound)
		return
	}
	if err != nil {
		s.log.Error("acknowledge incident failed", "id", id, "error", err)
		http.Error(w, "incident update failed", http.StatusInternalServerError)
		return
	}
	s.writeIncident(w, in)
}

// writeIncident writes one incident document with its body fields projected.
func (s *Server) writeIncident(w http.ResponseWriter, in *store.Incident) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(incidentDocumentOf(*in, s.now().UTC())); err != nil {
		s.log.Error("write incident document", "error", err)
	}
}

// incidentDocumentOf projects one stored incident. An open incident has no
// resolved_at and its duration is measured to now; a closed one is measured to
// its resolution.
func incidentDocumentOf(in store.Incident, now time.Time) incidentDocument {
	end := in.ResolvedAt
	if end.IsZero() {
		end = now
	}
	duration := end.Sub(in.OpenedAt)
	if duration < 0 {
		duration = 0
	}
	return incidentDocument{
		ID: in.ID,
		Resource: incidentResource{
			ID:   in.ResourceID,
			Kind: string(in.ResourceKind),
		},
		OpenedAt:        store.FormatTime(in.OpenedAt),
		ResolvedAt:      formatTime(in.ResolvedAt),
		AcknowledgedAt:  formatTime(in.AcknowledgedAt),
		ResultClass:     string(in.ResultClass),
		Class:           in.Class,
		Cause:           string(in.Cause),
		DurationSeconds: int64(duration / time.Second),
		Open:            in.ResolvedAt.IsZero(),
	}
}

// handleCreateSilence answers POST /api/v1/alerts/silence (§10.2).
//
// Silence suppresses delivery only: the handler records the silence and never
// touches an incident or a resource state (§9.1). The body carries exactly one
// of until and duration; duration is bounded to 90 days. The resource must
// resolve to a configured monitor or group, because a silence for an id nobody
// configured can never suppress anything and is a caller mistake (400).
func (s *Server) handleCreateSilence(w http.ResponseWriter, r *http.Request) {
	if s.silences == nil {
		http.Error(w, "silences unavailable", http.StatusServiceUnavailable)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxSilenceBody)
	var req silenceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, errInvalidBody.Error(), http.StatusBadRequest)
		return
	}
	if req.Resource == "" {
		http.Error(w, errMissingResource.Error(), http.StatusBadRequest)
		return
	}
	kind, ok := parseResourceKind(req.Kind)
	if !ok {
		http.Error(w, errInvalidKind.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Reason) > maxSilenceReason {
		http.Error(w, errReasonTooLong.Error(), http.StatusBadRequest)
		return
	}
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("silence scope failed", "error", err)
		http.Error(w, "silences unavailable", http.StatusServiceUnavailable)
		return
	}
	// Creating a silence for an invisible resource is a 404: a 400 would say
	// the resource is known but protected, and a 201 would change a resource
	// the caller may not see (§11.4, §13).
	if !scope.Contains(kind, req.Resource) {
		http.Error(w, "unknown resource", http.StatusNotFound)
		return
	}

	now := s.now().UTC()
	until, err := resolveSilenceUntil(req, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Existence is answered from the same snapshot the state route serves: an
	// unknown id is a bad request rather than a silence that can never fire.
	snap, err := s.provider.Snapshot(r.Context())
	if err != nil {
		s.log.Error("silence resource lookup failed", "error", err)
		http.Error(w, "silences unavailable", http.StatusServiceUnavailable)
		return
	}
	if !snapshotHasResource(snap, kind, req.Resource) {
		http.Error(w, "unknown resource", http.StatusBadRequest)
		return
	}

	silence := store.Silence{
		ResourceKind: kind,
		ResourceID:   req.Resource,
		CreatedAt:    now,
		Until:        until,
		Reason:       req.Reason,
	}
	id, err := s.silences.CreateSilence(r.Context(), silence)
	if err != nil {
		s.log.Error("create silence failed", "kind", kind, "resource", req.Resource, "error", err)
		http.Error(w, "silence not created", http.StatusInternalServerError)
		return
	}
	silence.ID = id

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	if err := json.NewEncoder(w).Encode(silenceDocumentOf(silence, now)); err != nil {
		s.log.Error("write silence document", "error", err)
	}
}

// resolveSilenceUntil applies the exactly-one-of rule and the duration bounds.
// An until at or before now (including exact equality) would make a silence
// that is already inactive, which the store rejects, so it is a 400 here. A
// duration is measured from the exact now and rounded up to the next whole
// second; either deadline is rejected if rounding pushes it past year 9999.
func resolveSilenceUntil(req silenceRequest, now time.Time) (time.Time, error) {
	if (req.Until == nil) == (req.Duration == nil) {
		return time.Time{}, errInvalidSilence
	}
	var until time.Time
	if req.Until != nil {
		parsed, err := time.Parse(time.RFC3339, *req.Until)
		if err != nil {
			return time.Time{}, errInvalidTime
		}
		// time.Parse truncates fractional digits beyond nanoseconds. Round
		// any discarded nonzero tail up to the next nanosecond first, so
		// both the future check and the whole-second ceiling stay exact.
		if i := strings.IndexAny(*req.Until, ".,"); i >= 0 {
			fraction := (*req.Until)[i+1:]
			if end := strings.IndexAny(fraction, "Z+-"); end > 9 && strings.Trim(fraction[9:end], "0") != "" {
				parsed = parsed.Add(time.Nanosecond)
			}
		}
		if !parsed.After(now) {
			return time.Time{}, errInvalidDuration
		}
		until = store.CeilTime(parsed)
	} else {
		d, err := time.ParseDuration(*req.Duration)
		if err != nil || d <= 0 || d > maxSilenceDuration {
			return time.Time{}, errInvalidDuration
		}
		until = store.CeilTime(now.Add(d))
	}
	if until.Year() > 9999 {
		return time.Time{}, errSilenceOutOfRange
	}
	return until, nil
}

// handleSilences answers GET /api/v1/alerts/silences (§10.2). active defaults
// to true, so the listing is the currently suppressing set unless the caller
// explicitly asks for every silence.
func (s *Server) handleSilences(w http.ResponseWriter, r *http.Request) {
	if s.silences == nil {
		http.Error(w, "silences unavailable", http.StatusServiceUnavailable)
		return
	}
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("silences scope failed", "error", err)
		http.Error(w, "silences unavailable", http.StatusServiceUnavailable)
		return
	}

	q := r.URL.Query()
	active := true
	if raw := q.Get("active"); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			http.Error(w, errInvalidActive.Error(), http.StatusBadRequest)
			return
		}
		active = parsed
	}
	limit, err := parseListLimit(q.Get("limit"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	now := s.now().UTC()
	// Same rule as the incident listing: the caller's resource set is part of
	// the query, before LIMIT (D11.5), so the store page is already
	// visible-only.
	filter := store.SilenceFilter{
		ActiveAt:       now,
		IncludeExpired: !active,
		AllVisible:     scope.All,
		Limit:          limit,
	}
	if !scope.All {
		filter.Visible = visibleRefs(scope)
	}
	rows, err := s.silences.SilencesPage(r.Context(), filter)
	if err != nil {
		s.log.Error("list silences failed", "error", err)
		http.Error(w, "silences unavailable", http.StatusServiceUnavailable)
		return
	}

	doc := silenceListDocument{Silences: make([]silenceDocument, 0, len(rows))}
	for _, si := range rows {
		doc.Silences = append(doc.Silences, silenceDocumentOf(si, now))
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		s.log.Error("write silence listing", "error", err)
	}
}

// handleDeleteSilence answers DELETE /api/v1/alerts/silences/{id} (§10.2).
//
// The row is read first so its covered resource can be checked against the
// caller's scope. An absent silence and one covering an invisible resource are
// the same 404: a denial must not confirm existence, and neither may be
// deleted (§11.4, §13). A real store fault is a generic 500.
func (s *Server) handleDeleteSilence(w http.ResponseWriter, r *http.Request) {
	if s.silences == nil {
		http.Error(w, "silences unavailable", http.StatusServiceUnavailable)
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("silence scope failed", "error", err)
		http.Error(w, "silences unavailable", http.StatusServiceUnavailable)
		return
	}

	// Delete must not touch a silence covering an invisible resource, and a
	// denial must not confirm that the row exists: absent and invisible are the
	// same 404. The resource is read first, so an invisible silence is never
	// deleted (§11.4, §13).
	existing, err := s.silences.SilenceByID(r.Context(), id)
	if err != nil {
		s.log.Error("silence lookup failed", "id", id, "error", err)
		http.Error(w, "silences unavailable", http.StatusServiceUnavailable)
		return
	}
	if existing == nil || !scope.Contains(existing.ResourceKind, existing.ResourceID) {
		http.Error(w, "unknown silence", http.StatusNotFound)
		return
	}

	if err := s.silences.DeleteSilence(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrSilenceNotFound) {
			// The row disappeared between the lookup and the delete: it is
			// absent now, which is the same 404.
			http.Error(w, "unknown silence", http.StatusNotFound)
			return
		}
		s.log.Error("delete silence failed", "id", id, "error", err)
		http.Error(w, "silence not deleted", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// silenceDocumentOf projects one stored silence. Active is computed at now;
// until is exclusive, so a silence whose until equals now is already inactive
// (§9.1).
func silenceDocumentOf(si store.Silence, now time.Time) silenceDocument {
	return silenceDocument{
		ID: si.ID,
		Resource: incidentResource{
			ID:   si.ResourceID,
			Kind: string(si.ResourceKind),
		},
		CreatedAt: store.FormatTime(si.CreatedAt),
		Until:     store.FormatTime(si.Until),
		Reason:    si.Reason,
		Active:    si.Until.After(now),
	}
}

// parseOptionalQueryTime parses an optional RFC 3339 query timestamp. An empty
// value means "no bound" and yields the zero time, which store.IncidentFilter
// reads as unset.
func parseOptionalQueryTime(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	return parseQueryTime(raw)
}

// parseListLimit resolves the bounded page size shared by the incident and
// silence listings: the default when absent, 400 when malformed or
// non-positive, and the hard cap when the caller asks for more. A malformed
// limit is a caller error rather than a silent default, because the caller
// would otherwise believe it received the page it asked for.
func parseListLimit(raw string) (int, error) {
	if raw == "" {
		return defaultIncidentPage, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, errInvalidLimit
	}
	if n > maxIncidentPage {
		return maxIncidentPage, nil
	}
	return n, nil
}

// parseID parses a path id. Incident and silence ids are positive; a zero or
// negative id names no row and a non-integer is malformed, so both are 400.
func parseID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		return 0, errInvalidIncidentID
	}
	return id, nil
}
