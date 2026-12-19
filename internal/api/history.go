package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/history"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

const (
	// defaultHistoryWindow is the window a caller that omits from gets: the
	// day up to `to` (§8.3.1's "last 24 hours" query).
	defaultHistoryWindow = 24 * time.Hour
	// maxHistoryWindow bounds one query. §8.4 requires history queries to be
	// prevented from loading unbounded datasets, and a window is the one input
	// the caller controls; 90 days is also §8.2's reduced-resolution horizon,
	// beyond which the underlying observations do not exist.
	maxHistoryWindow = 90 * 24 * time.Hour

	// defaultHistoryResults and maxHistoryResults bound the optional
	// include=results projection. A chart is drawn from `intervals`; `results`
	// is the recent-check list of §12.1, so a bounded page of them is enough
	// and an unbounded one is precisely the query §8.4 forbids.
	defaultHistoryResults = 50
	maxHistoryResults     = 200

	// maxHistoryTransitions and maxHistoryObservations bound the rows one
	// history query reads. They are caps, not pagination: a fetch that returns
	// exactly its cap is treated as truncated (there may be more rows the store
	// stopped returning), and the handler answers 422 rather than publishing a
	// summary computed over an incomplete window — an availability figure over a
	// truncated window is a false claim (§8.3.1). The window cap above is what
	// keeps these unreachable in practice — 90 days at the default 30s interval
	// is 259,200 observations, inside maxHistoryObservations.
	maxHistoryTransitions  = 20000
	maxHistoryObservations = 300000

	// maxHistoryBuckets bounds the warm-tier buckets one resolution=hourly
	// query publishes. The warm tier's bucket is 1h by default, so the 90-day
	// window cap is 2160 buckets — over this limit — and the caller is told to
	// narrow the window rather than served a page that silently stops at the
	// cap (§8.4, D-RUP).
	maxHistoryBuckets = 2000

	// maxHistoryMetadata bounds the rich metadata one check result publishes
	// (§5.5). The ingest path caps the stored extras well under this, so the
	// limit only ever rejects a row that did not come through it; metadata over
	// the bound is dropped rather than truncated, because a truncated JSON
	// object is not a smaller fact, it is an invalid one.
	maxHistoryMetadata = 8 << 10

	// resolutionAuto is the default query value: interval reconstruction from
	// the transition log, exactly as before Phase 7. resolutionHourly answers
	// from the warm rollups table instead (D-RUP).
	resolutionAuto   = "auto"
	resolutionHourly = "hourly"

	// resolutionIntervals is the resolution reported by an auto response. It
	// names the evidence actually used rather than echoing the query value, so
	// an explicit resolution=auto does not read as if it had used rollups.
	resolutionIntervals = "intervals"
)

// The bounded 400 causes. They are fixed strings rather than formatted errors:
// §10.1 requires consistent, bounded error responses, and echoing a caller's
// input back is neither.
var (
	errInvalidTime     = errors.New("invalid timestamp: want RFC 3339")
	errFromNotBefore   = errors.New("from must be before to")
	errWindowTooWide   = errors.New("window exceeds 90 days")
	errInvalidKind     = errors.New("invalid kind: want monitor or group")
	errMissingResource = errors.New("missing resource")
	// errInvalidResolution is the bounded 400 for any resolution value other
	// than auto or hourly. The accepted values are fixed, so the message names
	// them without echoing the caller's input (§10.1).
	errInvalidResolution = errors.New("invalid resolution: want auto or hourly")
	// errResultsNeedAuto is the bounded 400 for include=results on a warm-tier
	// query: only the interval reconstruction has check results to project, and
	// silently ignoring the parameter would answer a different question than the
	// one asked.
	errResultsNeedAuto = errors.New("include=results requires resolution=auto")
	// errWindowUnaligned is the bounded 400 for a warm-tier window that does not
	// tile the stored rollup grid. Buckets are summed whole, so a window whose
	// edges fall inside a bucket would either drop that bucket's overlap at
	// `from` or count time past `to`; shifting the window silently would answer
	// a different question than the one asked. A malformed (mixed-width or
	// off-grid) rollup set is refused the same way: the stored grid is the only
	// thing that can make the arithmetic exact.
	errWindowUnaligned = errors.New("window must align to the rollup bucket (e.g. resolution=hourly requires whole buckets)")
)

// historyErrorDocument is the bounded 422 body returned when a window holds more
// rows than can be summarised. It is JSON (not http.Error's plain text) so a
// client can branch on Error.Type, and both fields are fixed strings built only
// from the caps — never caller input (§10.1: bounded, consistent errors).
type historyErrorDocument struct {
	Error historyError `json:"error"`
}

// historyError is the machine-readable cause of a 422: Type is a stable token
// and Message is a bounded, human-readable hint.
type historyError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// writeWindowTooLarge answers 422 for a window over a fetch cap. It is used for
// both the transition and the observation cap; what names the overflowing rows
// and limit is the bounded, server-constructed message.
func writeWindowTooLarge(w http.ResponseWriter, what string, limit int) {
	doc := historyErrorDocument{Error: historyError{
		Type: "window_too_large",
		Message: fmt.Sprintf(
			"window contains more %s than can be summarised (limit %d); narrow the window",
			what, limit),
	}}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(doc)
}

// historyDocument is the §8.3.1 availability response, extended per §10.2 with
// the resource and the resolved window.
//
// Every availability figure carries both qualifiers and the covered-time
// denominator, so a client can verify the arithmetic instead of trusting it
// (§8.3.1). A response carrying availability without them is not conformant,
// which is why they are fields here rather than part of a nested block a
// producer could omit.
type historyDocument struct {
	Resource historyResource `json:"resource"`
	// Window echoes the resolved, validated query window. An omitted from or to
	// is resolved here rather than left to the client's guess.
	Window historyWindow `json:"window"`
	// Resolution names the evidence behind the document: "intervals" for the
	// default interval reconstruction, "hourly" for a warm-tier answer (D-RUP).
	// It is additive to the §8.3.1 shape: earlier clients simply ignore it.
	Resolution string `json:"resolution"`
	// Availability is the §8.3 quotient: available time over covered time, with
	// UP and DEGRADED available, DOWN not, and UNKNOWN excluded from BOTH
	// numerator and denominator. It is null when no evidence exists
	// (covered_seconds == 0) — not 0, which would read as "everything down".
	Availability *float64 `json:"availability"`
	// CoveredSeconds is the denominator of Availability: the seconds of the
	// window with a known, non-UNKNOWN state.
	CoveredSeconds int64 `json:"covered_seconds"`
	// Coverage is covered_seconds over the window duration (§8.3.1).
	Coverage float64 `json:"coverage"`
	// MaxObservationGapSeconds is the longest gap between consecutive
	// observations inside the window: an outage shorter than it is invisible
	// (§8.3.1).
	MaxObservationGapSeconds int64 `json:"max_observation_gap_seconds"`
	Observations             int   `json:"observations"`
	// ConfigGeneration is the highest configuration generation among the
	// transitions in the window, 0 when there are none (§6.6).
	ConfigGeneration int64 `json:"config_generation"`
	// Downsampled reports whether Intervals is a bucketed reduction of a window
	// that reconstructed more segments than the chart can carry.
	Downsampled bool `json:"downsampled"`
	// IntervalBucketSeconds is the (largest) width of a bucket when
	// Downsampled, and 0 otherwise.
	IntervalBucketSeconds int64             `json:"interval_bucket_seconds"`
	Intervals             []historyInterval `json:"intervals"`
	// Results is the recent-check projection of §12.1. It is present only for
	// kind=monitor with include=results: the pointer distinguishes "not asked
	// for" (omitted) from "asked for and empty" ([]).
	Results *[]historyResult `json:"results,omitempty"`
}

// historyResource identifies the queried resource: a stable id plus the kind
// that disambiguates the monitor and group id spaces (§4.4).
type historyResource struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// historyWindow is the resolved query window, RFC 3339 UTC (§10.1).
type historyWindow struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// historyInterval is one closed state segment, clipped to the window.
type historyInterval struct {
	State string `json:"state"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// historyResult is one check result in the include=results projection.
type historyResult struct {
	At          string `json:"at"`
	OK          bool   `json:"ok"`
	ResultClass string `json:"result_class"`
	LatencyMS   int64  `json:"latency_ms"`
	// Error is bounded (§13); the checker already bounded it, and this cap is
	// the API's own guarantee.
	Error string `json:"error"`
	// Metadata is the record's rich metadata (§5.5), published as the stored
	// JSON object rather than as a re-encoded string. It is omitted when the
	// row carries none, when the stored value is not valid JSON, or when it
	// exceeds maxHistoryMetadata.
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// hourlyHistoryDocument is the resolution=hourly response (D-RUP). It carries
// the same availability envelope as historyDocument — resource, window, null
// availability when nothing is covered, the covered denominator, coverage, the
// observation gap and the observation count — but the chart data is warm
// buckets rather than reconstructed intervals.
//
// It is a separate type rather than a variant field so neither mode can emit
// the other's chart key by accident: an hourly answer has `buckets`, an auto
// answer has `intervals`, and a client can branch on `resolution`.
type hourlyHistoryDocument struct {
	Resource historyResource `json:"resource"`
	Window   historyWindow   `json:"window"`
	// Resolution is always "hourly": the answer names the evidence it used.
	Resolution string `json:"resolution"`
	// BucketSeconds is the width of the stored rollup bucket, taken from the
	// rows the answer is built from, and 0 when the warm tier holds no rows for
	// the window (nothing to infer a width from). The window is required to be a
	// whole number of these buckets, which is what makes coverage exact. It is
	// additive: earlier clients ignore it.
	BucketSeconds int64 `json:"bucket_seconds"`
	// Buckets are the stored rollup rows whose bucket_start falls in the
	// window, oldest first. Empty (never omitted) when the warm tier has no
	// rows for the window: a resource may simply predate the warm tier, which
	// is not an error and not a 404.
	Buckets []historyBucket `json:"buckets"`
	// Availability is up/(up+down) over the buckets, and null when covered
	// seconds are zero. DEGRADED is already counted as up by the rollup writer
	// (§8.3, D-RUP).
	Availability *float64 `json:"availability"`
	// CoveredSeconds is up+down: UNKNOWN time is excluded from the denominator
	// (§8.3.1, D-RUP).
	CoveredSeconds int64 `json:"covered_seconds"`
	// Coverage is covered_seconds over the window duration; UNKNOWN is not
	// covered (§8.3.1).
	Coverage float64 `json:"coverage"`
	// MaxObservationGapSeconds includes gaps within and across buckets. It is
	// 0 when the warm tier is empty; if there are buckets but no measurable
	// pair, it uses the whole window (§8.3.1). Single-observation buckets
	// adjacent to missing-edge or inverted-timestamp breaks also fold in their
	// bucket fallback width without counting as a measured gap.
	MaxObservationGapSeconds int64 `json:"max_observation_gap_seconds"`
	// Observations is the sum of the buckets' observation counts. Corrupt
	// negative counts are excluded from this sum (while emitted raw in Buckets).
	Observations int64 `json:"observations"`
}

// historyBucket is one warm rollup row as published: a closed span and its
// whole-second availability accounting.
type historyBucket struct {
	From string `json:"from"`
	To   string `json:"to"`
	// UpSeconds counts UP and DEGRADED time: DEGRADED is available (§8.3).
	UpSeconds int64 `json:"up_seconds"`
	// DownSeconds counts DOWN time.
	DownSeconds int64 `json:"down_seconds"`
	// UnknownSeconds counts UNKNOWN and uncovered time; it is excluded from
	// both availability and coverage (§8.3.1).
	UnknownSeconds int64 `json:"unknown_seconds"`
	MaxGapSeconds  int64 `json:"max_gap_seconds"`
	Observations   int64 `json:"observations"`
}

// historyRange is a resolved, validated query window.
type historyRange struct {
	from, to time.Time
}

// handleHistory answers GET /api/v1/history (§8.3.1, §10.2).
//
// The handler fetches and projects; every figure it publishes is computed by
// internal/history from the transition log, so the same arithmetic backs the
// CLI and the panel. It reads through the read-only store pool, so a query
// never blocks the writer and cannot observe a half-committed transition
// (§8.1, §8.4).
//
// # Bounds and status codes
//
// The reads are capped at maxHistoryTransitions transitions and
// maxHistoryObservations observations. A window that reaches either cap is
// refused with 422 and a bounded JSON body
// `{"error":{"type":"window_too_large","message":"..."}}` rather than answered
// with a summary over a truncated window: an availability figure or observation
// gap computed from partial rows would be a false claim (§8.3.1). The caller
// narrows the window and retries.
//
// Malformed input (bad kind, missing resource, unparsable or reversed or
// over-wide window) is 400; an id nobody configured is 404; a query within the
// caps is 200 whether or not it found any evidence. The 422 body carries no
// availability, coverage, gap or count, so a client cannot mistake it for a
// partial document.
func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind, ok := parseResourceKind(q.Get("kind"))
	if !ok {
		http.Error(w, errInvalidKind.Error(), http.StatusBadRequest)
		return
	}
	id := q.Get("resource")
	if id == "" {
		http.Error(w, errMissingResource.Error(), http.StatusBadRequest)
		return
	}
	// resolution selects the evidence: the default interval reconstruction, or
	// the warm rollups table (D-RUP). It is validated before any store read so
	// a typo is a bounded 400 rather than a silently different answer.
	resolution, err := parseHistoryResolution(q.Get("resolution"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// include=results projects check rows, which only the interval
	// reconstruction reads. Refusing it on a warm-tier query is honest: the
	// alternative would be to ignore the parameter and answer a different
	// question than the caller asked.
	if resolution == resolutionHourly && wantsResults(q.Get("include")) {
		http.Error(w, errResultsNeedAuto.Error(), http.StatusBadRequest)
		return
	}

	// §11.4/§13: an invisible resource is indistinguishable from one that does
	// not exist. The scope check runs before the availability check and before
	// any store read, so a denial cannot be timed or probed against the log.
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("history scope failed", "error", err)
		http.Error(w, "history unavailable", http.StatusServiceUnavailable)
		return
	}
	if !scope.Contains(kind, id) {
		http.Error(w, "unknown resource", http.StatusNotFound)
		return
	}

	if s.history == nil {
		// The store reads are absent: the route exists, the data does not.
		http.Error(w, "history unavailable", http.StatusServiceUnavailable)
		return
	}

	window, err := s.resolveHistoryRange(q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx := r.Context()

	// Resource existence is answered from the same snapshot the state route
	// serves, so an id nobody configured is 404 rather than an empty history —
	// which would be indistinguishable from "configured, but idle"
	// (§10.1 consistent errors).
	snap, err := s.provider.Snapshot(ctx)
	if err != nil {
		s.log.Error("history resource lookup failed", "error", err)
		http.Error(w, "history unavailable", http.StatusServiceUnavailable)
		return
	}
	if !snapshotHasResource(snap, kind, id) {
		http.Error(w, "unknown resource", http.StatusNotFound)
		return
	}

	if resolution == resolutionHourly {
		s.writeHourlyHistory(w, r, kind, id, window)
		return
	}

	doc, err := s.autoHistoryDocument(ctx, kind, id, window)
	var capErr *historyCapError
	if errors.As(err, &capErr) {
		writeWindowTooLarge(w, capErr.what, capErr.limit)
		return
	}
	if err != nil {
		http.Error(w, "history unavailable", http.StatusServiceUnavailable)
		return
	}

	if kind == model.KindMonitor && wantsResults(q.Get("include")) {
		results, err := s.historyResults(ctx, id, window, resultsLimit(q))
		if err != nil {
			s.logHistoryError("results", kind, id, err)
			http.Error(w, "history unavailable", http.StatusServiceUnavailable)
			return
		}
		doc.Results = &results
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		s.log.Error("write history document", "error", err)
	}
}

// historyCapError reports that a store read returned exactly its cap, so the
// window may hold more rows than could be summarised. It carries the bounded
// description writeWindowTooLarge needs, and every caller maps it to the 422
// that refuses a truncated window (§8.3.1).
type historyCapError struct {
	what  string
	limit int
}

func (e *historyCapError) Error() string { return "history window too large: " + e.what }

// autoHistoryDocument performs the resolution=auto reads and reconstruction for
// one already-validated resource and window, and returns the §8.3.1 document
// without its optional results projection.
//
// Both the authenticated history handler and the anonymous public history route
// call it, so the interval reconstruction, its qualifiers and the fetch caps
// cannot diverge between the two surfaces. The caller owns everything before
// this point (kind/id validation, scope, existence, window resolution) and the
// results projection after it.
//
// A read that returns exactly its cap is reported as *historyCapError and must
// be answered with the bounded 422; every other read fault is logged here and
// must be answered 503 (§10.1, §13).
func (s *Server) autoHistoryDocument(ctx context.Context, kind model.ResourceKind, id string, window historyRange) (historyDocument, error) {
	var doc historyDocument

	prev, err := s.history.LastTransitionBefore(ctx, kind, id, window.from)
	if err != nil {
		s.logHistoryError("last transition", kind, id, err)
		return doc, err
	}
	rows, err := s.history.TransitionsBetween(ctx, kind, id, window.from, window.to, maxHistoryTransitions)
	if err != nil {
		s.logHistoryError("transitions", kind, id, err)
		return doc, err
	}
	// A fetch that returned exactly its cap may have more rows behind it. A
	// summary computed over that truncated window would present a partial
	// figure as a complete one, so the query is refused with a bounded 422
	// instead (§8.3.1).
	if len(rows) >= maxHistoryTransitions {
		return doc, &historyCapError{what: "transitions", limit: maxHistoryTransitions}
	}
	// The store orders these rows by transitions.id, which is the log's
	// ordering authority (§6.6) and the order history.FromTransitions
	// documents for its input. Re-establishing it here is cheap, and it makes
	// the reconstruction's precondition a local fact rather than an assumption
	// about a package this file does not own.
	sortTransitions(rows)

	// A monitor's observations are its check result times; a group's are its
	// transition timestamps, because group evaluations are not persisted as
	// results (§8.3.1).
	var observations []time.Time
	if kind == model.KindMonitor {
		if observations, err = s.history.ObservationsBetween(ctx, id, window.from, window.to, maxHistoryObservations); err != nil {
			s.logHistoryError("observations", kind, id, err)
			return doc, err
		}
		// Same cap reasoning as the transitions fetch above: exactly the cap
		// means the observation list may be incomplete, and an incomplete list
		// yields a dishonest max_observation_gap (§8.3.1).
		if len(observations) >= maxHistoryObservations {
			return doc, &historyCapError{what: "observations", limit: maxHistoryObservations}
		}
	} else {
		observations = make([]time.Time, 0, len(rows))
		for _, row := range rows {
			observations = append(observations, row.At)
		}
	}

	summary := history.FromTransitions(prev, rows, observations, history.Window{
		From: window.from,
		To:   window.to,
	})

	doc = historyDocument{
		Resource:                 historyResource{ID: id, Kind: string(kind)},
		Window:                   historyWindow{From: store.FormatTime(window.from), To: store.FormatTime(window.to)},
		Resolution:               resolutionIntervals,
		Availability:             summary.Availability,
		CoveredSeconds:           summary.CoveredSeconds,
		Coverage:                 summary.Coverage,
		MaxObservationGapSeconds: summary.MaxObservationGapSeconds,
		Observations:             summary.Observations,
		ConfigGeneration:         summary.ConfigGeneration,
		Downsampled:              summary.Downsampled,
		IntervalBucketSeconds:    summary.IntervalBucketSeconds,
		Intervals:                make([]historyInterval, 0, len(summary.Intervals)),
	}
	for _, iv := range summary.Intervals {
		doc.Intervals = append(doc.Intervals, historyInterval{
			State: string(iv.State),
			From:  store.FormatTime(iv.From),
			To:    store.FormatTime(iv.To),
		})
	}
	return doc, nil
}

// writeHourlyHistory answers resolution=hourly from the warm rollups table
// (D-RUP). It is the read-only counterpart of the interval reconstruction: no
// transition, observation or result row is read, so a resource whose
// high-resolution results have been pruned still answers.
//
// The scope and existence checks have already run in handleHistory, so an
// invisible resource is 404 here exactly as it is for an auto query. The read
// asks for one row beyond the cap: a fetch that returns the sentinel proves
// there are more buckets than can be published, and the handler answers 422
// instead of a summary over a truncated window (§8.3.1, §8.4).
//
// An empty warm tier is a 200 with `buckets: []`, `bucket_seconds: 0` and null
// availability, not a 404: the resource is configured, it simply predates the
// warm tier.
//
// The window must tile the stored rollup grid. Buckets are published whole, and
// covered time is their sum, so a window edge inside a bucket would either drop
// the bucket overlapping it or count time beyond the window. Rather than shift
// the window — which answers a question the caller did not ask — an unaligned
// window (or a rollup set whose rows do not share one grid anchored at `from`)
// is a bounded 400. With the grid enforced, the requested window is exactly the
// sum of its buckets and coverage is exact.
func (s *Server) writeHourlyHistory(w http.ResponseWriter, r *http.Request, kind model.ResourceKind, id string, window historyRange) {
	ctx := r.Context()
	rows, err := s.history.Rollups(ctx, kind, id, window.from, window.to, maxHistoryBuckets+1)
	if err != nil {
		s.logHistoryError("rollups", kind, id, err)
		http.Error(w, "history unavailable", http.StatusServiceUnavailable)
		return
	}
	if len(rows) > maxHistoryBuckets {
		writeWindowTooLarge(w, "rollup buckets", maxHistoryBuckets)
		return
	}
	bucketSeconds, err := validateRollupGrid(window, rows)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	doc := hourlyHistoryDocument{
		Resource:      historyResource{ID: id, Kind: string(kind)},
		Window:        historyWindow{From: store.FormatTime(window.from), To: store.FormatTime(window.to)},
		Resolution:    resolutionHourly,
		BucketSeconds: bucketSeconds,
		Buckets:       make([]historyBucket, 0, len(rows)),
	}

	var up, down int64
	// lastBoundary is the most recent bucket that carried valid, non-inverted
	// observation edge times. An empty bucket between two such buckets does not
	// interrupt the gap: the observations on either side are still consecutive,
	// and the gap spans the empty bucket. A bucket that HAS observations but
	// lacks edge times (a pre-migration row, or a bucket whose source instants
	// were pruned) or has inverted timestamps does interrupt it: a pair across
	// it is not a pair of consecutive observations, so no cross gap is claimed.
	var lastBoundary *store.Rollup
	haveGap := false
	// prevLegacy tracks whether the previous observed bucket lacked edge times
	// or had inverted timestamps, so a following single-observation bucket keeps
	// its fallback width when a different bucket already set haveGap.
	prevLegacy := false
	for i := range rows {
		b := &rows[i]
		doc.Buckets = append(doc.Buckets, historyBucket{
			From:           store.FormatTime(b.BucketStart),
			To:             store.FormatTime(b.BucketStart.Add(time.Duration(b.BucketSeconds) * time.Second)),
			UpSeconds:      b.UpSeconds,
			DownSeconds:    b.DownSeconds,
			UnknownSeconds: b.UnknownSeconds,
			MaxGapSeconds:  b.MaxGapSeconds,
			Observations:   b.Observations,
		})
		up += b.UpSeconds
		down += b.DownSeconds

		// Non-observed rows (including corrupt negative counts) neither
		// contribute a gap nor break adjacency between surrounding buckets.
		if b.Observations <= 0 {
			continue
		}
		doc.Observations += b.Observations
		if b.Observations >= 2 {
			doc.MaxObservationGapSeconds = max(doc.MaxObservationGapSeconds, b.MaxGapSeconds)
			haveGap = true
		}
		missingEdges := b.FirstObservationAt.IsZero() || b.LastObservationAt.IsZero()
		inverted := !missingEdges && (b.LastObservationAt.Before(b.FirstObservationAt) ||
			(lastBoundary != nil && b.FirstObservationAt.Before(lastBoundary.LastObservationAt)))
		if missingEdges || inverted {
			// Fold any single-observation fallback width adjacent to a missing-
			// edge or inverted-timestamp break without setting haveGap: windows
			// with no measured gap still report windowSeconds, while mixed
			// windows keep the bucket width.
			if b.Observations == 1 {
				doc.MaxObservationGapSeconds = max(doc.MaxObservationGapSeconds, b.MaxGapSeconds, b.BucketSeconds)
			}
			if lastBoundary != nil && lastBoundary.Observations == 1 {
				doc.MaxObservationGapSeconds = max(doc.MaxObservationGapSeconds, lastBoundary.MaxGapSeconds, lastBoundary.BucketSeconds)
			}
			prevLegacy = true
			lastBoundary = nil
			continue
		}
		if prevLegacy && b.Observations == 1 {
			// Keep the single-observation fallback width after a missing-edge
			// or inverted-timestamp break without claiming a measured gap.
			doc.MaxObservationGapSeconds = max(doc.MaxObservationGapSeconds, b.MaxGapSeconds, b.BucketSeconds)
		}
		prevLegacy = false
		if lastBoundary != nil {
			// Same whole-second truncation as history's observationGap, so the
			// hourly and raw paths report the same gap for the same pattern.
			gap := gapSeconds(lastBoundary.LastObservationAt, b.FirstObservationAt)
			doc.MaxObservationGapSeconds = max(doc.MaxObservationGapSeconds, gap)
			haveGap = true
		}
		lastBoundary = b
	}

	// §8.3's quotient over the warm tier: up/(up+down), with UNKNOWN excluded
	// from BOTH sides and null when nothing is covered. DEGRADED is already in
	// up_seconds (D-RUP), so it stays available here without special casing.
	doc.CoveredSeconds = up + down
	if doc.CoveredSeconds > 0 {
		availability := float64(up) / float64(doc.CoveredSeconds)
		doc.Availability = &availability
	}
	// Coverage is covered time over the requested window. UNKNOWN is not
	// covered, matching §8.3.1; a window the warm tier does not span reports
	// the fraction it does. The grid check above guarantees the window is a
	// whole number of buckets, so a fully covered window is exactly 1.0.
	if windowSeconds := int64(window.to.Sub(window.from) / time.Second); windowSeconds > 0 {
		doc.Coverage = float64(doc.CoveredSeconds) / float64(windowSeconds)
		if len(rows) > 0 && !haveGap {
			doc.MaxObservationGapSeconds = windowSeconds
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		s.log.Error("write hourly history document", "error", err)
	}
}

// gapSeconds is the whole-second span between two observations, never negative.
// Stored instants have second precision, so truncating division is exact; it is
// the same rule as history's durationSeconds and rollup's wholeSeconds, which
// keeps the hourly and raw paths in agreement (§8.3.1).
func gapSeconds(from, to time.Time) int64 {
	d := to.Sub(from)
	if d <= 0 {
		return 0
	}
	return int64(d / time.Second)
}

// validateRollupGrid checks that `window` is exactly tiled by the stored rollup
// grid and returns the bucket width to publish.
//
// The width comes from the rows, because the handler does not own the warm
// tier's configuration and must describe what is actually stored. Every row
// must share that width and start at `from + k*width`: a row of another width,
// or one off that grid, is a malformed warm tier (the writer only ever appends
// buckets on one grid), and summing it whole would make coverage a false claim.
//
// A window with no rows has no grid to infer: it is vacuously aligned and the
// width is 0. That is the empty-warm-tier case, which stays a 200.
func validateRollupGrid(window historyRange, rows []store.Rollup) (int64, error) {
	if !window.from.Before(window.to) {
		return 0, errWindowUnaligned
	}
	if len(rows) == 0 {
		return 0, nil
	}

	bucket := rows[0].BucketSeconds
	if bucket <= 0 {
		return 0, errWindowUnaligned
	}
	bucketDuration := time.Duration(bucket) * time.Second
	if window.to.Sub(window.from)%bucketDuration != 0 {
		return 0, errWindowUnaligned
	}
	for _, row := range rows {
		if row.BucketSeconds != bucket {
			return 0, errWindowUnaligned
		}
		if row.BucketStart.Before(window.from) || !row.BucketStart.Before(window.to) {
			return 0, errWindowUnaligned
		}
		if row.BucketStart.Sub(window.from)%bucketDuration != 0 {
			return 0, errWindowUnaligned
		}
	}
	return bucket, nil
}

// parseHistoryResolution resolves the optional resolution parameter. An
// omitted value is auto, preserving the pre-Phase-7 behavior; anything else is
// the caller's fault and is answered 400 with the fixed accepted values.
func parseHistoryResolution(raw string) (string, error) {
	switch raw {
	case "", resolutionAuto:
		return resolutionAuto, nil
	case resolutionHourly:
		return resolutionHourly, nil
	default:
		return "", errInvalidResolution
	}
}

// historyResults projects the recent-check list of §12.1: the newest results
// inside the window, oldest first so the list reads in the same direction as
// `intervals`.
//
// The read itself is window-scoped and bounded (at most maxHistoryResults), so
// the projection never loads more rows than the page it publishes.
func (s *Server) historyResults(ctx context.Context, id string, window historyRange, limit int) ([]historyResult, error) {
	recent, err := s.history.ResultsBetween(ctx, id, window.from, window.to, limit)
	if err != nil {
		return nil, err
	}
	out := make([]historyResult, 0, len(recent))
	for i := len(recent) - 1; i >= 0; i-- {
		r := recent[i]
		out = append(out, historyResult{
			At:          store.FormatTime(r.At),
			OK:          r.OK,
			ResultClass: string(r.Class),
			LatencyMS:   r.LatencyMS,
			Error:       boundedError(r.Err),
			Metadata:    historyMetadata(r.Metadata),
		})
	}
	return out, nil
}

// historyMetadata returns the stored metadata as the raw JSON the projection
// publishes, or nil when it must be omitted.
//
// Raw JSON keeps the value an object on the wire: encoding the column through a
// string field would publish `"{\"msg\":\"ok\"}"`, which a client would have to
// parse twice. json.Valid also accepts null, [] and a bare string, but ingest
// only ever writes objects, so such a value can only be a damaged row and is
// published as-is. A row whose column is not valid JSON is treated as having no
// metadata — the store only ever writes marshalled objects, so an invalid value
// is damage, and publishing it would make the response unparsable. The cap is a
// drop, not a truncation, for the same reason: half an object is still broken
// JSON. It is measured on the stored bytes; the emitted value can grow after
// the encoder escapes <, > and &.
func historyMetadata(stored string) json.RawMessage {
	if stored == "" || !json.Valid([]byte(stored)) || len(stored) > maxHistoryMetadata {
		return nil
	}
	return json.RawMessage(stored)
}

// resolveHistoryRange parses and validates from and to, applying the §8.3.1
// defaults. Every rejection it can produce is a 400: the caller's request is
// the only thing wrong with it (§10.1).
func (s *Server) resolveHistoryRange(q url.Values) (historyRange, error) {
	var r historyRange

	to := s.now().UTC().Truncate(time.Second)
	if raw := q.Get("to"); raw != "" {
		parsed, err := parseQueryTime(raw)
		if err != nil {
			return r, err
		}
		to = parsed
	}
	from := to.Add(-defaultHistoryWindow)
	if raw := q.Get("from"); raw != "" {
		parsed, err := parseQueryTime(raw)
		if err != nil {
			return r, err
		}
		from = parsed
	}

	switch {
	case !from.Before(to):
		// A zero-length or reversed window is a caller bug; answering it with
		// an empty history would hide the mistake behind a plausible response.
		return r, errFromNotBefore
	case to.Sub(from) > maxHistoryWindow:
		return r, errWindowTooWide
	}

	r.from, r.to = from, to
	return r, nil
}

// parseQueryTime parses one RFC 3339 timestamp and normalises it to the
// system's stored precision: UTC, whole seconds (§10.1). Truncating here rather
// than only on output keeps the echoed window identical to the range the store
// was queried for.
func parseQueryTime(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, errInvalidTime
	}
	return t.UTC().Truncate(time.Second), nil
}

// parseResourceKind resolves the required kind parameter.
func parseResourceKind(raw string) (model.ResourceKind, bool) {
	switch model.ResourceKind(raw) {
	case model.KindMonitor, model.KindGroup:
		return model.ResourceKind(raw), true
	default:
		return "", false
	}
}

// wantsResults reports whether the include parameter asks for the recent-check
// projection. The parameter is a comma-separated list so later phases can add
// to it without changing the name of the one value that exists today.
func wantsResults(include string) bool {
	for _, want := range strings.Split(include, ",") {
		if strings.TrimSpace(want) == "results" {
			return true
		}
	}
	return false
}

// resultsLimit resolves the page size of the results projection: the default
// when absent or unusable, clamped to maxHistoryResults. An unusable limit is
// not a 400 because the request is still answerable — the bound is a property
// of the response, not of the query (§8.4).
func resultsLimit(q url.Values) int {
	raw := q.Get("limit")
	if raw == "" {
		return defaultHistoryResults
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return defaultHistoryResults
	}
	if n > maxHistoryResults {
		return maxHistoryResults
	}
	return n
}

// snapshotHasResource reports whether the snapshot documents the resource.
// Existence, not state, is the question: a monitor that has never been checked
// is still configured, and its history query is answered rather than 404'd.
func snapshotHasResource(snap engine.Snapshot, kind model.ResourceKind, id string) bool {
	switch kind {
	case model.KindMonitor:
		for _, m := range snap.Monitors {
			if m.ID == id {
				return true
			}
		}
	case model.KindGroup:
		for _, g := range snap.Groups {
			if g.ID == id {
				return true
			}
		}
	}
	return false
}

// sortTransitions orders rows by transitions.id, the log's ordering authority
// and the order history.FromTransitions expects. `at` is deliberately not the
// sort key: it has second precision (§10.1), so two transitions written in the
// same second are ordered by id alone.
func sortTransitions(rows []model.Transition) {
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
}

// logHistoryError records a store fault with its cause; the caller is told only
// that history is unavailable (§10.1, §13: no internal detail on the wire).
func (s *Server) logHistoryError(what string, kind model.ResourceKind, id string, err error) {
	s.log.Error("history read failed", "read", what, "kind", kind, "resource", id, "error", err)
}
