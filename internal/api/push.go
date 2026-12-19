package api

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
)

const (
	// maxPushBody bounds the POST document before it is decoded (§10.1, §13).
	// A heartbeat is a few hundred bytes; 8 KiB matches the silence route's
	// bound and keeps a hostile body from being buffered.
	maxPushBody = 8 << 10

	// maxPushExtrasKeys bounds the metadata a heartbeat can record (§5.2,
	// §13). The cap is applied in sorted key order, so the surviving set is
	// reproducible: the 32 lowest keys win.
	maxPushExtrasKeys = 32

	// maxPushExtrasValue bounds one recorded value's JSON encoding at 1 KiB.
	// An oversize value is dropped, never truncated: a truncated JSON document
	// would be a different value than the one that was reported.
	maxPushExtrasValue = 1 << 10

	// pushStateHeader is the §5.2 state transport between the body and the
	// query parameter.
	pushStateHeader = "X-Risu-State"
)

// handlePush answers GET|POST /api/v1/push/{id}: one heartbeat for one push
// monitor (§5.2, §10.1).
//
// The route is deliberately outside authz.Router. Its credential is the
// monitor's push token, a per-monitor capability rather than a Principal, and
// §10.1 fixes the order of operations:
//
//  0. A method other than GET or POST is 405 (the method-less fallback
//     pattern routes it here; the /api/v1/ prefix would otherwise answer 404).
//  1. An unset PushRecorder is a deployment fault, answered 503 before any
//     monitor or token work (the file's convention for an absent dependency).
//  2. The monitor is resolved from the live configuration first. Unknown,
//     disabled and non-push ids are one indistinguishable 404, before any token
//     work: the id is not secret, and §10.1 accepts the 401-vs-404 distinction
//     as the documented cost of not pretending an unknown id exists.
//  3. The POST body is read and decoded (8 KiB bound). Empty is fine; invalid
//     JSON or JSON that is not an object is 400. A GET body is never read.
//  4. The token is taken in §10.1 precedence order and compared in constant
//     time. Wrong or missing is 401.
//  5. State is taken in §5.2 precedence order. An absent source falls through
//     to the next; a present value that is not up/down — including an explicit
//     empty value — is 400. JSON null for the body field is absent.
//  6. Extras are filtered by push.extract and capped, then recorded through
//     RecordPush with the server clock's receive instant. A heartbeat above the
//     monitor's admission rate is 429 with Retry-After and records nothing.
//
// The token is never logged, echoed or written into a response, an error or an
// event: the handler only ever compares it.
func (s *Server) handlePush(w http.ResponseWriter, r *http.Request) {
	// A cached heartbeat response would let a proxy absorb later reports and
	// silently drop them, so every answer — success or refusal — is no-store.
	w.Header().Set("Cache-Control", "no-store")

	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		// This branch is reached through the method-less fallback pattern: the
		// /api/v1/ prefix would otherwise answer 404 for a method nobody
		// declared, and §10.1 requires 405.
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.push == nil {
		http.Error(w, "push ingest unavailable", http.StatusServiceUnavailable)
		return
	}

	id := r.PathValue("id")
	monitor := s.pushMonitor(id)
	if monitor == nil {
		http.Error(w, "unknown monitor", http.StatusNotFound)
		return
	}

	body, ok := readPushBody(w, r)
	if !ok {
		return
	}

	if !pushTokenMatches(pushToken(r, body), monitor.Push.Token.Secret) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	state, ok := pushState(r, body)
	if !ok {
		http.Error(w, "invalid state: use up or down", http.StatusBadRequest)
		return
	}

	accepted, err := s.push.RecordPush(
		r.Context(), id, state == "up", pushMetadata(r, body, monitor.Push.Extract), s.now())
	if errors.Is(err, engine.ErrPushRateLimited) {
		// The report was refused before any write, so it is not an observation
		// (§10.1). 429 with Retry-After tells the sender to back off; the body
		// is fixed and adds no internal detail.
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "rate limited")
		return
	}
	if err != nil {
		// The cause is logged with the daemon's own detail; the caller learns
		// only that the report was not accepted (§10.1 bounded errors, §13).
		s.log.Error("push ingest failed", "monitor", id, "error", err)
		http.Error(w, "push ingest failed", http.StatusServiceUnavailable)
		return
	}
	if !accepted {
		// A reload may have removed, disabled or retyped the monitor between
		// the lookup and the record. It is the same 404 as a lookup miss.
		http.Error(w, "unknown monitor", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "OK")
}

// pushMonitor resolves the id against the live configuration (§5.2). Only an
// enabled monitor of type push with a resolved push block can accept a
// heartbeat; everything else is nil, which the caller maps to 404. The
// configuration pointer is read once per request, so a reload is observed by
// the next heartbeat rather than by an in-flight one.
func (s *Server) pushMonitor(id string) *config.Monitor {
	cfg := s.currentConfig()
	if cfg == nil {
		return nil
	}
	m := cfg.MonitorByID[id]
	if m == nil || !m.Enabled || m.Type != config.MonitorTypePush || m.Push == nil {
		return nil
	}
	return m
}

// readPushBody reads and decodes the POST body. It reports ok=false after
// writing the response itself, so the caller stops.
//
// Number values are decoded as json.Number so a reported integer is recorded
// with the exact digits the sender wrote; decoding through float64 would round
// a large id or counter silently. Trailing data after the object is rejected
// rather than ignored: a second document is not a heartbeat.
func readPushBody(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	if r.Method != http.MethodPost {
		// Only a POST body is a report source; a GET body is never read, so it
		// cannot influence the token, the state or the metadata.
		return nil, true
	}

	if r.Body == nil {
		// A hand-built request (or a middleware that dropped the body) may have
		// no body at all; wrapping or reading nil would panic, and an absent
		// body means the same as an empty one.
		r.Body = http.NoBody
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPushBody)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			// MaxBytesReader reports the bound through the read error; 400 is
			// this route's answer for any unusable body.
			http.Error(w, "request body too large", http.StatusBadRequest)
			return nil, false
		}
		http.Error(w, errInvalidBody.Error(), http.StatusBadRequest)
		return nil, false
	}
	if len(bytes.TrimSpace(data)) == 0 {
		// An empty report is a bare heartbeat: the state comes from the header,
		// the query or the up default.
		return nil, true
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil {
		http.Error(w, errInvalidBody.Error(), http.StatusBadRequest)
		return nil, false
	}
	if body == nil {
		// JSON null decodes to a nil map without an error, but it is not an
		// object and carries no field a report can use.
		http.Error(w, errInvalidBody.Error(), http.StatusBadRequest)
		return nil, false
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		http.Error(w, errInvalidBody.Error(), http.StatusBadRequest)
		return nil, false
	}
	return body, true
}

// pushToken applies the §10.1 token precedence: Authorization: Bearer, then the
// POST JSON body field auth, then the auth query parameter.
//
// Presence is what decides, exactly as authz.requestToken decides it for a
// principal: an Authorization header that is present but not a usable Bearer
// value must not fall back to a body or query token, or a caller could smuggle
// a second credential past the one the header declares. The same rule applies
// to a present body auth field.
func pushToken(r *http.Request, body map[string]any) string {
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		scheme, value, ok := strings.Cut(values[0], " ")
		if !ok || !strings.EqualFold(scheme, "bearer") {
			return ""
		}
		return strings.TrimSpace(value)
	}
	if body != nil {
		if v, present := body["auth"]; present {
			token, _ := v.(string)
			return token
		}
	}
	return r.URL.Query().Get("auth")
}

// pushTokenMatches compares the provided token with the monitor's resolved
// secret in constant time (§10.1).
//
// Both sides are hashed with SHA-256 before the comparison. The repo's
// principal authentication (authz.Resolver.Authenticate) accepts the length
// leakage ConstantTimeCompare has on unequal inputs — token length is not
// treated as secret material there. This route is different: it is reachable by
// any unauthenticated caller, so it must not reveal even the configured token's
// length through timing. Hashing makes both inputs a fixed 32 bytes, and the
// comparison then runs over equal-length digests.
//
// An empty secret never matches: the loader rejects one, and a credential that
// cannot be used must not authenticate. An empty provided token is rejected
// before hashing so a missing credential never costs a digest comparison.
func pushTokenMatches(provided, secret string) bool {
	if provided == "" || secret == "" {
		return false
	}
	providedSum := sha256.Sum256([]byte(provided))
	secretSum := sha256.Sum256([]byte(secret))
	return subtle.ConstantTimeCompare(providedSum[:], secretSum[:]) == 1
}

// pushState applies the §5.2 state precedence: the POST JSON body field state,
// then the X-Risu-State header, then the state query parameter, then up.
//
// Absent and present-but-empty are different: only an absent source falls
// through to the next one. A source that is present with an empty value — body
// "" , an empty header, or ?state= — is a value the sender supplied that is
// neither up nor down, so it is a 400 and records nothing. JSON null for the
// body field is the one exception: it is treated as absent, because a null
// carries no value at all. The comparison is case-insensitive and accepts only
// up and down.
func pushState(r *http.Request, body map[string]any) (string, bool) {
	raw, present := "", false
	if body != nil {
		if value, found := body["state"]; found && value != nil {
			text, ok := value.(string)
			if !ok {
				return "", false
			}
			raw, present = text, true
		}
	}
	if !present {
		if values := r.Header.Values(pushStateHeader); len(values) > 0 {
			raw, present = values[0], true
		}
	}
	if !present {
		if values, found := r.URL.Query()["state"]; found {
			raw, present = "", true
			if len(values) > 0 {
				raw = values[0]
			}
		}
	}
	if !present {
		return "up", true
	}
	switch strings.ToLower(raw) {
	case "up":
		return "up", true
	case "down":
		return "down", true
	default:
		return "", false
	}
}

// pushMetadata builds the recorded metadata from the union of the query
// parameters and the POST body fields, minus the two transport fields auth and
// state (§5.2).
//
// A key present in both transports takes the body value: the body is the
// structured report, and the query is its URL-safe shorthand. Repeated query
// values take the first, so the result does not depend on order. Body values
// keep their JSON type.
func pushMetadata(r *http.Request, body map[string]any, extract []string) map[string]any {
	if len(extract) == 0 {
		// Absent or empty push.extract records nothing: extras are opt-in.
		return nil
	}

	extras := make(map[string]any)
	for key, values := range r.URL.Query() {
		if key == "auth" || key == "state" || len(values) == 0 {
			continue
		}
		extras[key] = values[0]
	}
	for key, value := range body {
		if key == "auth" || key == "state" {
			continue
		}
		extras[key] = value
	}

	all := false
	allowed := make(map[string]struct{}, len(extract))
	for _, key := range extract {
		if key == "*" {
			all = true
		}
		allowed[key] = struct{}{}
	}

	keys := make([]string, 0, len(extras))
	for key := range extras {
		if !all {
			if _, ok := allowed[key]; !ok {
				// A key the configuration did not name is dropped silently: a
				// sender must not be able to widen the recorded metadata.
				continue
			}
		}
		keys = append(keys, key)
	}
	// Sorting makes both caps reproducible: the lowest keys survive.
	sort.Strings(keys)

	metadata := make(map[string]any, len(keys))
	for _, key := range keys {
		if len(metadata) >= maxPushExtrasKeys {
			break
		}
		raw, err := json.Marshal(extras[key])
		if err != nil || len(raw) > maxPushExtrasValue {
			// An unrenderable or oversize value is dropped whole; truncating
			// would record a value nobody reported.
			continue
		}
		metadata[key] = extras[key]
	}
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}
