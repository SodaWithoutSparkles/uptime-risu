package api

import (
	"encoding/json"
	"net/http"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// monitorListDocument is the GET /api/v1/monitors body for a caller holding the
// full projection. The array is always present, empty rather than null, so a
// client never has to distinguish "no monitors" from a missing key (§10.1).
type monitorListDocument struct {
	Monitors []monitorReport `json:"monitors"`
}

// statusOnlyMonitorListDocument is the GET /api/v1/monitors body for a
// status-only caller (§12.1).
type statusOnlyMonitorListDocument struct {
	Monitors []statusOnlyMonitorReport `json:"monitors"`
}

// groupListDocument is the GET /api/v1/groups body for a caller holding the full
// projection.
type groupListDocument struct {
	Groups []groupReport `json:"groups"`
}

// statusOnlyGroupListDocument is the GET /api/v1/groups body for a status-only
// caller (§12.1).
type statusOnlyGroupListDocument struct {
	Groups []statusOnlyGroupReport `json:"groups"`
}

// warningsDocument is the GET /api/v1/warnings body (§4.3). The diagnostics use
// config.Diagnostic's own JSON tags, so the route and `risu config validate
// --format json` render one shape.
type warningsDocument struct {
	Warnings []config.Diagnostic `json:"warnings"`
}

// handleMonitors answers GET /api/v1/monitors with the caller's visible
// monitors, in the same projection /api/v1/state uses (§10.2, §11.4). A
// status-only caller receives the reduced row and only published resources; its
// scope normally already contains only published resources, and the explicit
// check keeps the projection correct on its own.
func (s *Server) handleMonitors(w http.ResponseWriter, r *http.Request) {
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("monitors scope failed", "error", err)
		http.Error(w, "monitors unavailable", http.StatusServiceUnavailable)
		return
	}
	snap, err := s.provider.Snapshot(r.Context())
	if err != nil {
		s.log.Error("monitors snapshot failed", "error", err)
		http.Error(w, "monitors unavailable", http.StatusServiceUnavailable)
		return
	}

	var doc any
	if scope.StatusOnly {
		rows := make([]statusOnlyMonitorReport, 0, len(snap.Monitors))
		for _, m := range snap.Monitors {
			if !m.Published || !scope.Contains(model.KindMonitor, m.ID) {
				continue
			}
			rows = append(rows, statusOnlyMonitorReportFor(m))
		}
		doc = statusOnlyMonitorListDocument{Monitors: rows}
	} else {
		rows := make([]monitorReport, 0, len(snap.Monitors))
		for _, m := range snap.Monitors {
			if !scope.Contains(model.KindMonitor, m.ID) {
				continue
			}
			rows = append(rows, monitorReportFor(m))
		}
		doc = monitorListDocument{Monitors: rows}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		// The status line and the body are already on the wire, so this can
		// only be reported.
		s.log.Error("write monitor listing", "error", err)
	}
}

// handleMonitor answers GET /api/v1/monitors/{id} (§10.2).
//
// An unknown id, an id outside the caller's scope and — for a status-only
// caller — an unpublished monitor are one answer: 404 "unknown resource". A
// denial must not confirm that a resource exists (§11.4, §13), and the same
// rule is what /history and the incident routes already follow.
func (s *Server) handleMonitor(w http.ResponseWriter, r *http.Request) {
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("monitor scope failed", "error", err)
		http.Error(w, "monitors unavailable", http.StatusServiceUnavailable)
		return
	}
	snap, err := s.provider.Snapshot(r.Context())
	if err != nil {
		s.log.Error("monitor snapshot failed", "error", err)
		http.Error(w, "monitors unavailable", http.StatusServiceUnavailable)
		return
	}

	id := r.PathValue("id")
	var found *engine.MonitorView
	for i := range snap.Monitors {
		if snap.Monitors[i].ID == id {
			found = &snap.Monitors[i]
			break
		}
	}
	if found == nil || !scope.Contains(model.KindMonitor, id) ||
		(scope.StatusOnly && !found.Published) {
		http.Error(w, "unknown resource", http.StatusNotFound)
		return
	}

	var doc any = monitorReportFor(*found)
	if scope.StatusOnly {
		doc = statusOnlyMonitorReportFor(*found)
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		s.log.Error("write monitor", "error", err)
	}
}

// handleGroups answers GET /api/v1/groups with the caller's visible groups
// (§10.2, §11.4). The projection is the snapshot document's own, including the
// withheld-child counts: a group may reveal that it has children it cannot
// name, never what they are.
func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("groups scope failed", "error", err)
		http.Error(w, "groups unavailable", http.StatusServiceUnavailable)
		return
	}
	snap, err := s.provider.Snapshot(r.Context())
	if err != nil {
		s.log.Error("groups snapshot failed", "error", err)
		http.Error(w, "groups unavailable", http.StatusServiceUnavailable)
		return
	}

	var doc any
	if scope.StatusOnly {
		kinds := resourceKinds(snap)
		rows := make([]statusOnlyGroupReport, 0, len(snap.Groups))
		for _, g := range snap.Groups {
			if !g.Published || !scope.Contains(model.KindGroup, g.ID) {
				continue
			}
			rows = append(rows, statusOnlyGroupReportFor(snap, g, kinds, scope))
		}
		doc = statusOnlyGroupListDocument{Groups: rows}
	} else {
		kinds := resourceKinds(snap)
		states := resourceStates(snap)
		rows := make([]groupReport, 0, len(snap.Groups))
		for _, g := range snap.Groups {
			if !scope.Contains(model.KindGroup, g.ID) {
				continue
			}
			rows = append(rows, s.groupReportFor(g, kinds, states, scope))
		}
		doc = groupListDocument{Groups: rows}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		s.log.Error("write group listing", "error", err)
	}
}

// handleGroup answers GET /api/v1/groups/{id} (§10.2).
//
// The visibility rules match handleMonitor: unknown, out of scope, or — for a
// status-only caller — unpublished all answer 404 "unknown resource".
func (s *Server) handleGroup(w http.ResponseWriter, r *http.Request) {
	scope, err := s.requestScope(r.Context())
	if err != nil {
		s.log.Error("group scope failed", "error", err)
		http.Error(w, "groups unavailable", http.StatusServiceUnavailable)
		return
	}
	snap, err := s.provider.Snapshot(r.Context())
	if err != nil {
		s.log.Error("group snapshot failed", "error", err)
		http.Error(w, "groups unavailable", http.StatusServiceUnavailable)
		return
	}

	id := r.PathValue("id")
	var found *engine.GroupView
	for i := range snap.Groups {
		if snap.Groups[i].ID == id {
			found = &snap.Groups[i]
			break
		}
	}
	if found == nil || !scope.Contains(model.KindGroup, id) ||
		(scope.StatusOnly && !found.Published) {
		http.Error(w, "unknown resource", http.StatusNotFound)
		return
	}

	var doc any
	if scope.StatusOnly {
		doc = statusOnlyGroupReportFor(snap, *found, resourceKinds(snap), scope)
	} else {
		doc = s.groupReportFor(*found, resourceKinds(snap), resourceStates(snap), scope)
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		s.log.Error("write group", "error", err)
	}
}

// handleWarnings answers GET /api/v1/warnings with the active configuration's
// environmental warnings, suppressed ones included (§4.3, §10.2).
//
// The route permission is the whole policy: warnings describe the node's
// configuration, not a resource, so they are deliberately not scope-filtered
// (§11.3). There is no snapshot read either — the engine has carried the
// warnings since the configuration last loaded.
func (s *Server) handleWarnings(w http.ResponseWriter, _ *http.Request) {
	if s.warnings == nil {
		http.Error(w, "warnings unavailable", http.StatusServiceUnavailable)
		return
	}

	warnings := s.warnings.Warnings()
	if warnings == nil {
		warnings = make([]config.Diagnostic, 0)
	}
	// The provider may hand back the slice it owns: copying first keeps the
	// projection from mutating stored diagnostics. make+copy also keeps an
	// empty list non-nil, so the JSON body carries [] rather than null.
	projected := make([]config.Diagnostic, len(warnings))
	copy(projected, warnings)
	warnings = projected
	for i := range warnings {
		warnings[i] = warningProjection(warnings[i])
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(warningsDocument{Warnings: warnings}); err != nil {
		s.log.Error("write warnings", "error", err)
	}
}

// nodeLevelWarningPath is the fixed configuration path of a node-level warning
// in the API projection: the path names the rule, not the local key, monitor
// index or file that triggered it.
const nodeLevelWarningPath = "risu.networking.outbound_source_address"

// warningProjection withholds local details from node-level warnings and
// replaces executable diagnostics that can quote a configured command.
func warningProjection(d config.Diagnostic) config.Diagnostic {
	if d.ID == config.WarnExecMissingDependency {
		d.Message = "a required executable was not found or cannot be executed"
	}
	if !d.NodeLevel {
		return d
	}
	d.Resource = ""
	d.Path = nodeLevelWarningPath
	d.File = ""
	d.Line = 0
	return d
}
