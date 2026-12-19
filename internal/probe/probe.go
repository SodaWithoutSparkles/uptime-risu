package probe

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/eval"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
	"github.com/sodawithoutsparkles/uptime-risu/internal/sched"
)

// Options is one probe run's inputs. The CLI resolves Concurrency from
// `--concurrency` and falls back to `risu.concurrency` (cli.md).
type Options struct {
	// Only is a path.Match glob over monitor IDs; "" probes every enabled
	// monitor that has a check. Push monitors are never probed (§5.2), and a
	// pattern that matches only push monitors is reported through Report.Err.
	// A malformed pattern is reported the same way.
	Only string
	// Timeout overrides every check's configured timeout when it is > 0; a
	// zero value leaves each monitor's own timeout in place.
	Timeout time.Duration
	// Concurrency is the maximum number of checks in flight. Values below 1 are
	// treated as 1, so a probe always runs at least one check.
	Concurrency int
	// NoGroups skips group evaluation entirely; Report.Groups stays empty.
	NoGroups bool
	// Clock supplies the report timestamp. Nil means the production clock.
	Clock clock.Clock
}

// MonitorResult is one monitor's probe outcome. Probed is always true for the
// entries Report.Probed holds — only executed checks appear there — and exists
// so the stable JSON shape can carry an unprobed row later without a schema
// change. Metadata is the check's rich metadata (§5.5) and Warning is its
// stable warning identifier (§4.3); neither changes State.
type MonitorResult struct {
	ID       string
	State    model.State
	Class    model.ResultClass
	Latency  time.Duration
	Detail   string
	Metadata map[string]any
	Warning  string
	Probed   bool
}

// GroupResult is one group evaluated from the raw results, in configuration
// order. State is EXCLUDED for a disabled group. Quorum and Floor are the
// group's resolved thresholds: QuorumThreshold (k or T) and the effective
// DegradedFloor, which is what cli.md prints as "floor F, quorum Q".
// TolerateDegraded is the §6.4 allowance as configured: nil means the operator
// omitted it, which is unlimited for every policy except ANY (where it behaves
// as 0). Children lists the member IDs in configuration order.
type GroupResult struct {
	ID               string
	State            model.State
	Policy           model.Policy
	Up               int
	Degraded         int
	Down             int
	Unknown          int
	Excluded         int
	Quorum           int
	Floor            int
	TolerateDegraded *int
	Children         []string
	// Weight sums are the WEIGHTED decision inputs in weight units (§6.2).
	// They are always reported, so a weighted verdict can be checked instead of
	// looking inconsistent with the child counts.
	AvailableWeight int
	UnknownWeight   int
	TotalWeight     int
}

// Report is one probe run's full result.
//
// Err is the only error channel: the entrypoint's signature returns a Report,
// so an unusable invocation (a malformed --only glob, a nil configuration)
// yields an otherwise empty Report carrying the error, which the CLI renders as
// a usage error and exits 2 (cli.md).
type Report struct {
	Probed        []MonitorResult
	Groups        []GroupResult
	TotalMonitors int
	GeneratedAt   time.Time
	Err           error
}

// Run probes every selected monitor exactly once, bounded by a sched.Limiter,
// and evaluates the group tree from the raw results (§19.3, D20).
//
// It opens no database, constructs no notifier, contacts no daemon and records
// nothing; see the package doc for why that holds structurally.
func Run(ctx context.Context, cfg *config.Config, opts Options) Report {
	clk := opts.Clock
	if clk == nil {
		clk = clock.Real()
	}
	report := Report{GeneratedAt: clk.Now()}
	if cfg == nil {
		report.Err = errors.New("no configuration to probe")
		return report
	}
	report.TotalMonitors = len(cfg.Monitors)

	selected, err := selectMonitors(cfg, opts.Only)
	if err != nil {
		report.Err = err
		return report
	}

	report.Probed = runAll(ctx, selected, opts)
	if opts.NoGroups {
		return report
	}

	byID := make(map[string]MonitorResult, len(report.Probed))
	for _, r := range report.Probed {
		byID[r.ID] = r
	}
	report.Groups = evaluateGroups(cfg, byID)
	return report
}

// selectMonitors returns the enabled monitors matching only that have a check
// to run, in configuration order. An empty pattern selects every enabled
// monitor with a check. A malformed pattern is rejected up front, so it can
// never silently select nothing.
//
// Push monitors are skipped: a push monitor has no active probe, because it
// reports its own state to its ingest endpoint (§5.2), so running it through
// execute would invent a config_error. When --only matched push monitors and
// nothing that has a check, that is reported explicitly — an empty report would
// look like a broken glob. A mixed selection probes the monitors that have
// checks and succeeds.
//
// An --only pattern that matches no monitor at all, or only disabled ones, is
// also a usage error: nothing was probed, and a deploy gate built on a typo must
// fail loudly rather than pass by checking nothing. The two cases are
// distinguished because the operator's next step differs: a typo in the glob
// versus a monitor that exists but is disabled.
func selectMonitors(cfg *config.Config, only string) ([]*config.Monitor, error) {
	if only != "" {
		if _, err := path.Match(only, ""); err != nil {
			return nil, fmt.Errorf("invalid --only pattern %q: %w", only, err)
		}
	}

	selected := make([]*config.Monitor, 0, len(cfg.Monitors))
	var matchedPush []*config.Monitor
	matchedAny := false
	for _, m := range cfg.Monitors {
		if m == nil {
			continue
		}
		if only != "" {
			ok, err := path.Match(only, m.ID)
			if err != nil {
				return nil, fmt.Errorf("invalid --only pattern %q: %w", only, err)
			}
			if !ok {
				continue
			}
			matchedAny = true
		}
		if !m.Enabled {
			continue
		}
		// A push monitor reports its own state to its ingest endpoint, so there
		// is nothing to probe. Selecting it here would fall through execute's
		// default branch and report a fake config_error.
		if m.Type == config.MonitorTypePush {
			matchedPush = append(matchedPush, m)
			continue
		}
		selected = append(selected, m)
	}
	if only != "" && len(selected) == 0 {
		if len(matchedPush) > 0 {
			return nil, noCheckError(matchedPush)
		}
		if matchedAny {
			return nil, fmt.Errorf("probe: --only %q matched only disabled monitors", only)
		}
		return nil, fmt.Errorf("probe: --only %q matched no monitors", only)
	}
	return selected, nil
}

// noCheckError explains an --only selection that matched push monitors and
// nothing that has a check. It names each monitor's ingest endpoint, because
// that is the operator's actual next step: make the sender call it (§5.2).
func noCheckError(push []*config.Monitor) error {
	if len(push) == 1 {
		return fmt.Errorf("push monitor %q has no check to probe: it reports its own state to %s",
			push[0].ID, pushIngestRoute(push[0].ID))
	}

	names := make([]string, 0, len(push))
	routes := make([]string, 0, len(push))
	for _, m := range push {
		names = append(names, fmt.Sprintf("%q", m.ID))
		routes = append(routes, pushIngestRoute(m.ID))
	}
	return fmt.Errorf("push monitors %s have no checks to probe: they report their own state to %s",
		strings.Join(names, ", "), strings.Join(routes, ", "))
}

// pushIngestRoute is the heartbeat ingest route a push monitor reports to
// (§5.2, §10.1). internal/api serves it; the probe package only names it, so a
// skipped push monitor can point the operator at the endpoint.
func pushIngestRoute(id string) string {
	return "/api/v1/push/" + id
}

// runAll executes every monitor exactly once and returns the results in
// configuration order.
//
// Concurrency is bounded by a sched.Limiter: the launch loop acquires a slot
// before starting a goroutine and, when the limiter refuses, waits for a
// running check to finish before retrying. Because a refusal implies every slot
// is occupied, the wait cannot deadlock and no goroutine is parked on a
// saturated slot (§7). Both limiter caps are set to the same bound: a probe is
// a bounded one-shot, and only the total cap is meaningful here.
func runAll(ctx context.Context, monitors []*config.Monitor, opts Options) []MonitorResult {
	results := make([]MonitorResult, len(monitors))
	if len(monitors) == 0 {
		return results
	}

	n := opts.Concurrency
	if n < 1 {
		n = 1
	}
	limiter := sched.New(n, n)
	done := make(chan struct{}, n)

	inflight := 0
	for i, m := range monitors {
		for {
			release, ok := limiter.TryAcquire(spawnsChild(m))
			if ok {
				inflight++
				go func(i int, m *config.Monitor, release func()) {
					defer func() {
						release()
						done <- struct{}{}
					}()
					results[i] = probeMonitor(ctx, m, opts.Timeout)
				}(i, m, release)
				break
			}
			// Every slot is occupied; wait for one check to finish.
			<-done
			inflight--
		}
	}
	for inflight > 0 {
		<-done
		inflight--
	}
	return results
}

// spawnsChild reports whether a check spawns a child process. ICMP, DNS and
// script do (internal/sched's second cap); HTTP, TCP and TLS do not: the TLS
// check is an in-process handshake.
func spawnsChild(m *config.Monitor) bool {
	return m.Type == config.MonitorTypeICMP ||
		m.Type == config.MonitorTypeDNS ||
		m.Type == config.MonitorTypeScript
}

// probeMonitor runs one monitor's check and maps the outcome to a monitor
// state: a healthy check is UP, every other class is DOWN (§5.4.3 — execution
// errors are DOWN). The class is retained as the diagnostic.
func probeMonitor(ctx context.Context, m *config.Monitor, override time.Duration) MonitorResult {
	out := execute(ctx, m, override)
	state := model.StateDown
	if out.OK {
		state = model.StateUp
	}
	return MonitorResult{
		ID:       m.ID,
		State:    state,
		Class:    out.Class,
		Latency:  out.Latency,
		Detail:   out.Err,
		Metadata: out.Metadata,
		Warning:  out.Warning,
		Probed:   true,
	}
}

// checkStatusRanges converts the resolved config ranges into the checker's
// plain Range type. The two types are deliberately separate so internal/check
// does not import internal/config.
func checkStatusRanges(ranges []config.Range) []check.Range {
	if len(ranges) == 0 {
		return nil
	}
	out := make([]check.Range, len(ranges))
	for i, r := range ranges {
		out[i] = check.Range{Lo: r.Lo, Hi: r.Hi}
	}
	return out
}

// execute dispatches to the checker for the monitor's type. override replaces
// the monitor's configured timeout when it is positive (cli.md's --timeout).
func execute(ctx context.Context, m *config.Monitor, override time.Duration) check.Outcome {
	timeout := m.Timeout
	if override > 0 {
		timeout = override
	}
	// The effective source is resolved at load time; parse it once per check,
	// exactly as the engine does, so `risu probe` observes the same egress. The
	// loader is the validating gate: an unparsable value can only come from a
	// hand-built configuration, and it fails closed instead of using the route
	// default.
	source, sourceErr := checkSource(m.SourceAddress)
	if sourceErr != nil {
		return configFault("source_address is not a valid address; the configuration layer rejected it")
	}

	switch m.Type {
	case config.MonitorTypeHTTP:
		if m.HTTP == nil {
			return configFault("http monitor has no http block")
		}
		return check.HTTP(ctx, check.HTTPCheck{
			URL:             m.HTTP.URL,
			Method:          m.HTTP.Method,
			Headers:         m.HTTP.Headers,
			Body:            m.HTTP.Body,
			ExpectStatus:    checkStatusRanges(m.HTTP.ExpectStatus),
			ExpectBody:      m.HTTP.ExpectBody,
			ExpectBodyRegex: m.HTTP.ExpectBodyRegex,
			FollowRedirects: m.HTTP.FollowRedirects,
			MaxRedirects:    m.HTTP.MaxRedirects,
			Timeout:         timeout,
			AllowPrivate:    m.AllowPrivate,
			Source:          source,
			JSONMetadata:    m.RichMetadata == config.RichMetadataJSON,
		})
	case config.MonitorTypeTCP:
		if m.TCP == nil {
			return configFault("tcp monitor has no tcp block")
		}
		return check.TCP(ctx, check.TCPCheck{
			Socket:       m.TCP.Socket,
			Target:       m.TCP.Target,
			Port:         m.TCP.Port,
			Timeout:      timeout,
			AllowPrivate: m.AllowPrivate,
			Source:       source,
		})
	case config.MonitorTypeICMP:
		if m.ICMP == nil {
			return configFault("icmp monitor has no icmp block")
		}
		return check.ICMP(ctx, check.ICMPCheck{
			Target:       m.ICMP.Target,
			Count:        m.ICMP.Count,
			Timeout:      timeout,
			Dialect:      m.ICMP.Dialect,
			RichMetadata: m.RichMetadata == config.RichMetadataICMP,
			AllowPrivate: m.AllowPrivate,
			Source:       source,
		})
	case config.MonitorTypeDNS:
		if m.DNS == nil {
			return configFault("dns monitor has no dns block")
		}
		return check.DNS(ctx, check.DNSCheck{
			Target:        m.DNS.Target,
			RecordType:    m.DNS.RecordType,
			Server:        m.DNS.Server,
			ExpectRCode:   m.DNS.ExpectRCode,
			ExpectAnswers: m.DNS.ExpectAnswers,
			MinAnswers:    m.DNS.MinAnswers,
			Timeout:       timeout,
			RichMetadata:  m.RichMetadata == config.RichMetadataDNS,
			AllowPrivate:  m.AllowPrivate,
			Source:        source,
		})
	case config.MonitorTypeTLS:
		if m.TLS == nil {
			return configFault("tls monitor has no tls block")
		}
		return check.TLS(ctx, check.TLSCheck{
			Target:       m.TLS.Target,
			Port:         m.TLS.Port,
			ServerName:   m.TLS.ServerName,
			MinDays:      m.TLS.MinDays,
			Timeout:      timeout,
			RichMetadata: m.RichMetadata == config.RichMetadataTLS,
			AllowPrivate: m.AllowPrivate,
			Source:       source,
		})
	case config.MonitorTypeScript:
		if m.Script == nil {
			return configFault("script monitor has no script block")
		}
		return check.Script(ctx, check.ScriptCheck{
			Command:      m.Script.Command,
			Args:         m.Script.Args,
			Timeout:      timeout,
			JSONMetadata: m.RichMetadata == config.RichMetadataJSON,
		})
	default:
		return configFault(fmt.Sprintf("unknown monitor type %q", m.Type))
	}
}

// checkSource parses a resolved monitor's effective source address. Empty means
// the route default. The configuration layer validated the literal, so an error
// here can only come from a hand-built configuration; the caller fails closed.
func checkSource(raw string) (*netguard.Source, error) {
	if raw == "" {
		return nil, nil
	}
	return netguard.ParseSource(raw)
}

// configFault builds a config_error outcome for a defect that validation should
// already have rejected. It mirrors internal/check's own result shape, with a
// non-nil metadata map so serialisers see {} rather than null.
func configFault(msg string) check.Outcome {
	return check.Outcome{
		OK:       false,
		Class:    model.ResultConfigError,
		Err:      msg,
		Metadata: map[string]any{},
	}
}

// evaluateGroups evaluates every configured group from the raw results, child
// groups before their parents, and returns the results in configuration order.
//
// Evaluation is pure (§6.5): a disabled child is EXCLUDED, an enabled child
// that was not probed (filtered out by --only) is UNKNOWN, and everything else
// contributes its raw state. No hysteresis and no staleness apply.
func evaluateGroups(cfg *config.Config, probed map[string]MonitorResult) []GroupResult {
	states := make(map[string]model.State, len(cfg.Groups))
	results := make(map[string]GroupResult, len(cfg.Groups))

	for _, g := range groupOrder(cfg) {
		children := make([]eval.Child, 0, len(g.Members))
		ids := make([]string, 0, len(g.Members))
		for _, mem := range g.Members {
			ids = append(ids, mem.ID)
			children = append(children, eval.Child{
				ID:     mem.ID,
				State:  childState(mem, probed, states),
				Weight: mem.Weight,
			})
		}

		res := eval.Evaluate(eval.GroupSpec{
			Policy:           g.Policy,
			QuorumThreshold:  g.QuorumThreshold,
			DegradedFloor:    g.EvaluatorDegradedFloor(),
			TolerateDegraded: g.TolerateDegraded,
		}, children)

		state := res.State
		if !g.Enabled {
			state = model.StateExcluded
		}
		states[g.ID] = state
		results[g.ID] = GroupResult{
			ID:               g.ID,
			State:            state,
			Policy:           g.Policy,
			Up:               res.Up,
			Degraded:         res.Degraded,
			Down:             res.Down,
			Unknown:          res.Unknown,
			Excluded:         res.Excluded,
			Quorum:           g.QuorumThreshold,
			Floor:            g.DegradedFloor,
			TolerateDegraded: g.TolerateDegraded,
			Children:         ids,
			AvailableWeight:  res.AvailableWeight,
			UnknownWeight:    res.UnknownWeight,
			TotalWeight:      res.TotalWeight,
		}
	}

	out := make([]GroupResult, 0, len(cfg.Groups))
	for _, g := range cfg.Groups {
		if r, ok := results[g.ID]; ok {
			out = append(out, r)
		}
	}
	return out
}

// childState resolves one member's state for evaluation. A disabled member is
// EXCLUDED (§5.4.5); an enabled monitor that was not probed is UNKNOWN ("no
// trustworthy observation", §6.3); an enabled group uses the state computed for
// it, which groupOrder guarantees is already available.
func childState(mem config.Member, probed map[string]MonitorResult, groups map[string]model.State) model.State {
	if !mem.Enabled {
		return model.StateExcluded
	}
	if mem.Kind == model.KindGroup {
		if s, ok := groups[mem.ID]; ok {
			return s
		}
		return model.StateUnknown
	}
	if r, ok := probed[mem.ID]; ok {
		return r.State
	}
	return model.StateUnknown
}

// groupOrder sorts the configured groups so every group comes after the groups
// it contains (Kahn over the child→parent edges, configuration index breaking
// ties). The same idea as internal/engine's ordering, implemented here so the
// probe package never imports the engine (§19.3). Configuration validation
// rejects membership cycles (§6.1), so the fallback that appends the remainder
// in configuration order is unreachable for a loaded configuration.
func groupOrder(cfg *config.Config) []*config.Group {
	index := make(map[string]int, len(cfg.Groups))
	for i, g := range cfg.Groups {
		if g.ID != "" {
			index[g.ID] = i
		}
	}

	indegree := make(map[string]int, len(index))
	parents := make(map[string][]string, len(index))
	for id := range index {
		indegree[id] = 0
	}
	for _, g := range cfg.Groups {
		if _, ok := index[g.ID]; !ok {
			continue
		}
		for _, mem := range g.Members {
			if mem.Kind != model.KindGroup {
				continue
			}
			if _, ok := index[mem.ID]; !ok {
				continue
			}
			indegree[g.ID]++
			parents[mem.ID] = append(parents[mem.ID], g.ID)
		}
	}

	remaining := make(map[string]bool, len(index))
	for id := range index {
		remaining[id] = true
	}

	out := make([]*config.Group, 0, len(cfg.Groups))
	for len(remaining) > 0 {
		next := ""
		for id := range remaining {
			if indegree[id] != 0 {
				continue
			}
			if next == "" || index[id] < index[next] {
				next = id
			}
		}
		if next == "" {
			for _, g := range cfg.Groups {
				if remaining[g.ID] {
					out = append(out, g)
				}
			}
			break
		}
		delete(remaining, next)
		out = append(out, cfg.Groups[index[next]])
		for _, p := range parents[next] {
			indegree[p]--
		}
	}
	return out
}
