package api

import (
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// localProbeName is the probe identity used when the configuration declares no
// name (D17: the panel keys its client-side store by probe id, so the field is
// never empty).
const localProbeName = "local"

// stateDocument is the §10.2 snapshot. The keys are fixed by §10.2 and by
// docs/development/cli.md and are snake_case throughout, so the document is defined here
// rather than inferred from engine.Snapshot's field names: a rename inside the
// engine must not silently rename a published key.
type stateDocument struct {
	// Probe identifies the probe that produced the document (D17). The panel
	// stores state per probe id so a second probe is additive rather than a
	// restructuring of the client store (§12.2).
	Probe probeReport `json:"probe"`
	// GeneratedAt is when the snapshot was composed, RFC 3339 UTC with second
	// precision (§10.1).
	GeneratedAt string          `json:"generated_at"`
	Monitors    []monitorReport `json:"monitors"`
	Groups      []groupReport   `json:"groups"`
}

// probeReport names the probe the document came from (§10.2, D17).
type probeReport struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// PublicURL is the probe's configured externally reachable origin
	// (`risu.public_url`), so a panel can link to the probe that produced the
	// document. It is omitted when not configured. It is part of the probe
	// object, so the status-only document carries it too: it is the probe's
	// address, not resource evidence.
	PublicURL string `json:"public_url,omitempty"`
	// OverdueGraceMS is the configured overdue grace (`risu.overdue_grace`) in
	// milliseconds, matching the latency_ms / interval_ms convention. The panel
	// applies it before flagging a monitor overdue; it is presentation only and
	// never changes evaluation. It is always present, so a client that omits the
	// field in its model still sees the configured 0 for a disabled grace.
	OverdueGraceMS int64 `json:"overdue_grace_ms"`
}

// monitorReport is one monitor's snapshot entry (§10.2).
type monitorReport struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	State       string `json:"state"`
	ResultClass string `json:"result_class"`
	// LastCheckAt is null when the monitor has never been checked: a zero
	// timestamp would name a time the probe never observed (§5.4.4).
	LastCheckAt *string `json:"last_check_at"`
	// NextCheckAt is null for a monitor that is not scheduled (§7).
	NextCheckAt *string `json:"next_check_at"`
	LatencyMS   int64   `json:"latency_ms"`
	Error       string  `json:"error"`
	// SchedulerLagMS is 0 when the last execution started on time (§7).
	SchedulerLagMS int64 `json:"scheduler_lag_ms"`
	Enabled        bool  `json:"enabled"`
	Published      bool  `json:"published"`
	// Type is the monitor's declared check type (§5.2). It is what lets a
	// client tell a push monitor, which never runs a probe, from an actively
	// probed one.
	Type string `json:"type"`
	// IntervalMS is the effective check / heartbeat period (§5.4.2), in
	// milliseconds to match the latency_ms / scheduler_lag_ms convention.
	IntervalMS int64 `json:"interval_ms"`
	// MaxAgeMS is the effective staleness window (§5.4.4), in milliseconds.
	// For a push monitor it is the missed-heartbeat deadline.
	MaxAgeMS int64 `json:"max_age_ms"`
}

// groupReport is one group's snapshot entry (§10.2, extended for §12.1).
type groupReport struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Policy string `json:"policy"`
	// Published reports whether the group is in the anonymous public view
	// (§12.1).
	Published bool `json:"published"`
	// Tolerate is null for the default, unlimited budget (§6.4): an explicit 0
	// is the strict setting and must not be conflated with it.
	Tolerate         *int `json:"tolerate_degraded"`
	DegradedFloor    int  `json:"degraded_floor"`
	DegradedChildren int  `json:"degraded_children"`
	// QuorumThreshold is the effective quorum threshold of §6.2.1: k for
	// QUORUM, T for WEIGHTED, and the derived enabled-child count n for ALL and
	// ANY, which ignore a configured threshold entirely. It is 0 only when the
	// policy needs a configured value and the server was built without Deps
	// .Config.
	//
	// It is not one of §10.2's listed group fields, but §12.1's group detail
	// must state "which one the current state was decided by" — the threshold
	// or the floor — and it cannot do that from the floor alone.
	QuorumThreshold int `json:"quorum_threshold"`
	// UpChildren, DownChildren and UnknownChildren classify the group's enabled
	// children by their current state in this same document (§12.1: which
	// threshold decided the state is only answerable against the counts).
	// DEGRADED children are counted by degraded_children alone (§6.4): a
	// degraded child is available but it is not UP, and folding it into UP
	// would make the quorum arithmetic unverifiable.
	UpChildren       int      `json:"up_children"`
	DownChildren     int      `json:"down_children"`
	UnknownChildren  int      `json:"unknown_children"`
	ConfigGeneration int64    `json:"config_generation"`
	Children         []string `json:"children"`
	// WithheldChildren is the number of children the caller may not see. The
	// identities are never listed: a count is permitted, an enumeration is not
	// (§11.4).
	WithheldChildren int `json:"withheld_children"`
	// Weights is the configured weight of every visible enabled child in weight
	// units (1 when unset, §6.2). It is what lets the panel verify a WEIGHTED
	// verdict from the document alone (Phase 5): the state's deciding threshold
	// is only checkable against the per-child weights.
	Weights map[string]int `json:"weights"`
	// AvailableWeight, UnknownWeight and TotalWeight are the WEIGHTED decision
	// inputs of the group's most recent evaluation (§6.2): Σw(UP) + Σw(DEGRADED),
	// Σw(UNKNOWN) and Σw over every enabled child. They travel with the state so
	// the panel can re-derive a WEIGHTED verdict instead of trusting it.
	//
	// They are null when a child is withheld: a weight sum over hidden children
	// is a count that reveals them (§11.4, D25). WeightsComplete distinguishes
	// "summed over everything" from "not reported" without overloading zero.
	AvailableWeight *int `json:"available_weight"`
	UnknownWeight   *int `json:"unknown_weight"`
	TotalWeight     *int `json:"total_weight"`
	WeightsComplete bool `json:"weights_complete"`
}

// snapshotDocument projects engine.Snapshot into the published document with
// full visibility. It is the Deps.Config-only projection a caller with the All
// scope receives; handleState uses snapshotDocumentFor with the request's scope.
func (s *Server) snapshotDocument(snap engine.Snapshot) stateDocument {
	return s.snapshotDocumentFor(snap, authz.Scope{All: true})
}

// snapshotDocumentFor projects engine.Snapshot into the published document,
// filtered to the caller's scope (§11.4).
//
// Filtering happens here, in the projection, not in the engine: the engine
// monitors every configured resource regardless of who is asking, and the API
// is the boundary that decides what a caller may see (§16 Phase 6, D25).
//
// Resource kind is resolved the way engine.stateOf resolves a child id: a
// monitor wins a collision with a group, so a group's child is filtered by the
// same kind the evaluator used.
func (s *Server) snapshotDocumentFor(snap engine.Snapshot, scope authz.Scope) stateDocument {
	doc := stateDocument{
		Probe:       s.probeReport(),
		GeneratedAt: store.FormatTime(snap.GeneratedAt),
		Monitors:    make([]monitorReport, 0, len(snap.Monitors)),
		Groups:      make([]groupReport, 0, len(snap.Groups)),
	}

	kinds := resourceKinds(snap)
	states := resourceStates(snap)

	for _, m := range snap.Monitors {
		if !scope.Contains(model.KindMonitor, m.ID) {
			continue
		}
		doc.Monitors = append(doc.Monitors, monitorReportFor(m))
	}

	for _, g := range snap.Groups {
		if !scope.Contains(model.KindGroup, g.ID) {
			continue
		}
		doc.Groups = append(doc.Groups, s.groupReportFor(g, kinds, states, scope))
	}
	return doc
}

// monitorReportFor projects one monitor into its full snapshot entry (§10.2).
// The listing and detail routes use it too, so the field set cannot drift from
// the snapshot document's.
func monitorReportFor(m engine.MonitorView) monitorReport {
	return monitorReport{
		ID:             m.ID,
		Name:           m.Name,
		State:          string(m.State),
		ResultClass:    string(m.ResultClass),
		LastCheckAt:    formatTime(m.LastCheckAt),
		NextCheckAt:    formatTime(m.NextCheckAt),
		LatencyMS:      m.LatencyMS,
		Error:          boundedError(m.Error),
		SchedulerLagMS: m.SchedulerLag.Milliseconds(),
		Enabled:        m.Enabled,
		Published:      m.Published,
		Type:           string(m.Type),
		IntervalMS:     m.Interval.Milliseconds(),
		MaxAgeMS:       m.MaxAge.Milliseconds(),
	}
}

// groupReportFor projects one group into its full snapshot entry, filtered to
// the caller's scope (§10.2, §11.4). kinds and states are the snapshot-wide
// indexes resourceKinds and resourceStates build; the caller shares them across
// every group rather than rebuilding them per row.
func (s *Server) groupReportFor(g engine.GroupView, kinds map[string]model.ResourceKind, states map[string]model.State, scope authz.Scope) groupReport {
	up, down, unknown, degraded := 0, 0, 0, 0
	visible := make([]string, 0, len(g.Children))
	weights := make(map[string]int, len(g.Children))
	withheld := 0
	for _, child := range g.Children {
		kind, known := kinds[child]
		if !known {
			// A snapshot that omits the child resource cannot be filtered
			// by kind. A full-visibility scope still shows it (the engine's
			// document is authoritative); a scoped caller treats it as
			// withheld rather than guessing a kind.
			if !scope.All {
				withheld++
				continue
			}
		} else if !scope.Contains(kind, child) {
			withheld++
			continue
		}
		visible = append(visible, child)
		switch states[child] {
		case model.StateUp:
			up++
		case model.StateDown:
			down++
		case model.StateUnknown:
			unknown++
		case model.StateDegraded:
			degraded++
		}
		// A child the engine reports no weight for is 1, the §6.2 default,
		// so ALL and ANY groups still state their unit weights rather than
		// omitting the key.
		w := g.Weights[child]
		if w == 0 {
			w = 1
		}
		weights[child] = w
	}
	// The engine's DegradedChildren counts every enabled child; with a
	// withheld child it could disclose that child's state. The visible
	// count is derived from the document's own states in that case. With
	// nothing withheld the engine's number is authoritative and matches
	// what the evaluator decided.
	if withheld == 0 {
		degraded = g.DegradedChildren
	}

	report := groupReport{
		ID:               g.ID,
		Name:             g.Name,
		State:            string(g.State),
		Policy:           string(g.Policy),
		Published:        g.Published,
		Tolerate:         g.TolerateDegraded,
		DegradedFloor:    g.DegradedFloor,
		DegradedChildren: degraded,
		QuorumThreshold:  s.quorumThreshold(g),
		UpChildren:       up,
		DownChildren:     down,
		UnknownChildren:  unknown,
		ConfigGeneration: g.ConfigGeneration,
		Children:         visible,
		WithheldChildren: withheld,
		Weights:          weights,
		WeightsComplete:  withheld == 0,
	}
	if withheld == 0 {
		report.AvailableWeight = intPtr(g.AvailableWeight)
		report.UnknownWeight = intPtr(g.UnknownWeight)
		report.TotalWeight = intPtr(g.TotalWeight)
	}
	return report
}

// resourceKinds indexes every snapshot resource id by kind. A monitor wins a
// collision with a group, which is the precedence engine.stateOf uses when it
// resolves a child id.
func resourceKinds(snap engine.Snapshot) map[string]model.ResourceKind {
	kinds := make(map[string]model.ResourceKind, len(snap.Monitors)+len(snap.Groups))
	for _, g := range snap.Groups {
		kinds[g.ID] = model.KindGroup
	}
	for _, m := range snap.Monitors {
		kinds[m.ID] = model.KindMonitor
	}
	return kinds
}

// resourceStates indexes every snapshot resource id by state. A monitor wins a
// collision with a group, matching resourceKinds.
func resourceStates(snap engine.Snapshot) map[string]model.State {
	states := make(map[string]model.State, len(snap.Monitors)+len(snap.Groups))
	for _, g := range snap.Groups {
		states[g.ID] = g.State
	}
	for _, m := range snap.Monitors {
		states[m.ID] = m.State
	}
	return states
}

// statusOnlyDocument is the reduced projection a status-only principal receives
// (§12.1). The named structs are separate from monitorReport/groupReport on
// purpose: omitempty cannot express "omit a false boolean" or "omit a zero
// count", so a pointer or a distinct type is the only way to keep the fields out
// of the document entirely.
type statusOnlyDocument struct {
	Probe       probeReport               `json:"probe"`
	GeneratedAt string                    `json:"generated_at"`
	Monitors    []statusOnlyMonitorReport `json:"monitors"`
	Groups      []statusOnlyGroupReport   `json:"groups"`
}

// statusOnlyMonitorReport is the status-only monitor row: state only, with no
// diagnostic, timing, latency or policy field.
type statusOnlyMonitorReport struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Published bool   `json:"published"`
	Enabled   bool   `json:"enabled"`
}

// statusOnlyGroupReport is the status-only group row.
type statusOnlyGroupReport struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	State            string   `json:"state"`
	Published        bool     `json:"published"`
	Children         []string `json:"children"`
	WithheldChildren int      `json:"withheld_children"`
}

// statusOnly projects a snapshot for a status-only caller: only published
// resources and the five/six whitelisted fields (§12.1). Child counts, weights,
// thresholds and diagnostics are all omitted — the reduced role exists because
// its holder may see state, not evidence.
func (s *Server) statusOnly(snap engine.Snapshot, scope authz.Scope) statusOnlyDocument {
	doc := statusOnlyDocument{
		Probe:       s.probeReport(),
		GeneratedAt: store.FormatTime(snap.GeneratedAt),
		Monitors:    make([]statusOnlyMonitorReport, 0, len(snap.Monitors)),
		Groups:      make([]statusOnlyGroupReport, 0, len(snap.Groups)),
	}

	kinds := resourceKinds(snap)

	for _, m := range snap.Monitors {
		if !m.Published || !scope.Contains(model.KindMonitor, m.ID) {
			continue
		}
		doc.Monitors = append(doc.Monitors, statusOnlyMonitorReportFor(m))
	}
	for _, g := range snap.Groups {
		if !g.Published || !scope.Contains(model.KindGroup, g.ID) {
			continue
		}
		doc.Groups = append(doc.Groups, statusOnlyGroupReportFor(snap, g, kinds, scope))
	}
	return doc
}

// statusOnlyMonitorReportFor projects one monitor into the reduced status-only
// row (§12.1). The listing and detail routes use it too.
func statusOnlyMonitorReportFor(m engine.MonitorView) statusOnlyMonitorReport {
	return statusOnlyMonitorReport{
		ID:        m.ID,
		Name:      m.Name,
		State:     string(m.State),
		Published: m.Published,
		Enabled:   m.Enabled,
	}
}

// statusOnlyGroupReportFor projects one group into the reduced status-only row,
// withholding every child the caller may not see or that is not published
// (§12.1, §11.4).
func statusOnlyGroupReportFor(snap engine.Snapshot, g engine.GroupView, kinds map[string]model.ResourceKind, scope authz.Scope) statusOnlyGroupReport {
	children := make([]string, 0, len(g.Children))
	withheld := 0
	for _, child := range g.Children {
		if !scope.Contains(kinds[child], child) || !isPublishedChild(snap, kinds[child], child) {
			withheld++
			continue
		}
		children = append(children, child)
	}
	return statusOnlyGroupReport{
		ID:               g.ID,
		Name:             g.Name,
		State:            string(g.State),
		Published:        g.Published,
		Children:         children,
		WithheldChildren: withheld,
	}
}

// isPublishedChild reports whether the child resource is published. A
// status-only scope normally contains only published resources already; this
// check keeps the projection correct on its own, independently of the resolver
// that produced the scope.
func isPublishedChild(snap engine.Snapshot, kind model.ResourceKind, id string) bool {
	switch kind {
	case model.KindMonitor:
		for _, m := range snap.Monitors {
			if m.ID == id {
				return m.Published
			}
		}
	case model.KindGroup:
		for _, g := range snap.Groups {
			if g.ID == id {
				return g.Published
			}
		}
	}
	return false
}

// intPtr returns a pointer to a copy of v, so a report never aliases engine
// state.
func intPtr(v int) *int { return &v }

// probeReport names this probe. The configured name is the id as well (§4.4:
// stable identities are declared, never derived), and an unnamed probe reports
// "local" for both fields so the panel always has a key to store under (D17).
func (s *Server) probeReport() probeReport {
	name := ""
	publicURL := ""
	var overdueGraceMS int64
	if cfg := s.currentConfig(); cfg != nil {
		name = cfg.Risu.Name
		publicURL = cfg.Risu.PublicURL
		overdueGraceMS = cfg.Risu.OverdueGrace.Milliseconds()
	}
	if name == "" {
		name = localProbeName
	}
	return probeReport{ID: name, Name: name, PublicURL: publicURL, OverdueGraceMS: overdueGraceMS}
}

// quorumThreshold returns the effective quorum threshold of a group (§6.2.1).
//
// ALL and ANY derive it from their enabled child count and ignore any
// configured value, so it is always answerable from the snapshot alone. QUORUM
// and WEIGHTED need k or T, which is configuration; without Deps.Config the
// field is reported as 0, which the panel must read as "not reported" rather
// than as a threshold of zero.
func (s *Server) quorumThreshold(g engine.GroupView) int {
	switch g.Policy {
	case model.PolicyAll, model.PolicyAny:
		return len(g.Children)
	}
	cfg := s.currentConfig()
	if cfg == nil {
		return 0
	}
	if cg := cfg.GroupByID[g.ID]; cg != nil {
		return cg.QuorumThreshold
	}
	return 0
}

// formatTime renders a timestamp in the one form the whole system uses —
// RFC 3339 UTC, second precision, through store.FormatTime (§10.1, §6.6). The
// zero time is null: absent, not 0001-01-01T00:00:00Z.
func formatTime(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	out := store.FormatTime(t)
	return &out
}

// boundedError caps a diagnostic at model.MaxDiagnosticLen bytes without
// splitting a UTF-8 rune (§5.4.3 bounded diagnostics, §13). The result stream
// uses the same helper, so the snapshot and the live frames never disagree on
// truncation.
func boundedError(s string) string {
	return model.BoundedDiagnostic(s)
}
