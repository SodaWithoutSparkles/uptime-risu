package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/probe"
)

// probeUsage is §19.3's synopsis, which cli.md repeats.
const probeUsage = "usage: risu probe [--config PATH] [--only GLOB] [--timeout D] [--concurrency N] [--no-groups] [--format text|json]\n"

// probeResultLabel is the D20 label every text probe run carries, so a probe
// result is never mistaken for the daemon's recorded state (§19.3). It is a
// stable, greppable sentence rather than a banner.
const probeResultLabel = "risu: probe result \u2014 evaluated from raw checks, not recorded state"

// risuProbe implements `risu probe` (§19.3, D20).
//
// It executes every selected monitor check exactly once through internal/probe
// and prints the results plus the group tree evaluated from them. It opens no
// database, constructs no notifier and contacts no daemon: the probe package
// cannot import store, bus, notify or engine, which is the structural guarantee
// (§19.3). It uses the same config.Load as `risud -check` and
// `risu config validate`, so there is no second validation path (D19).
func risuProbe(e env, args []string) int {
	fs := flag.NewFlagSet("risu probe", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), probeUsage) }

	var (
		configPath  string
		only        string
		timeout     time.Duration
		concurrency int
		noGroups    bool
		format      string
	)
	fs.StringVar(&configPath, "config", "", "configuration file or directory (default: the cli.md discovery order)")
	fs.StringVar(&only, "only", "", "probe only monitors whose ID matches this glob (default: all)")
	fs.DurationVar(&timeout, "timeout", 0, "override every check timeout (default: each monitor's own)")
	fs.IntVar(&concurrency, "concurrency", 0, "maximum concurrent checks (default: risu.concurrency)")
	fs.BoolVar(&noGroups, "no-groups", false, "skip group evaluation")
	fs.StringVar(&format, "format", formatText, "output format: text or json")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	// Explicitly provided flags are the only ones validated: an absent
	// --timeout (0) defers to each monitor's own timeout and an absent
	// --concurrency (0) defers to risu.concurrency, so their zero values are
	// "unset", not "invalid" (§19.3, cli.md).
	provided := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { provided[f.Name] = true })

	if fs.NArg() > 0 {
		fmt.Fprintf(e.stderr, "risu: unexpected argument %q\n%s", fs.Arg(0), probeUsage)
		return ExitUsage
	}
	if format != formatText && format != formatJSON {
		fmt.Fprintf(e.stderr, "risu: unknown format %q, expected %s or %s\n%s",
			format, formatText, formatJSON, probeUsage)
		return ExitUsage
	}
	if provided["timeout"] && timeout <= 0 {
		fmt.Fprintf(e.stderr, "risu: --timeout must be a positive duration such as 2s, got %s\n%s", timeout, probeUsage)
		return ExitUsage
	}
	if provided["concurrency"] && concurrency < 1 {
		fmt.Fprintf(e.stderr, "risu: --concurrency must be at least 1, got %d\n%s", concurrency, probeUsage)
		return ExitUsage
	}

	path, err := e.discoverConfig(configPath)
	if err != nil {
		fmt.Fprintf(e.stderr, "risu: %v\n", err)
		return ExitUsage
	}

	// §4.2: a structurally invalid configuration is never probed. The
	// diagnostics are the shared loader's, rendered exactly as `risud -check`
	// renders them, and the exit code is cli.md's configuration error.
	cfg, diags := config.Load(path, config.Options{})
	if cfg == nil || diags.HasErrors() {
		renderDiagnostics(e.stdout, checkSummary(path, diags), diags)
		fmt.Fprintf(e.stderr, "risu: %s is not a valid configuration; nothing was probed\n", path)
		return ExitUsage
	}

	// The default is risu.concurrency (§4.5, §3.1); cli.md calls it
	// `probe.concurrency`, which is the stale name of the same block.
	effective := concurrency
	if effective <= 0 {
		effective = cfg.Risu.Concurrency
	}

	report := probe.Run(context.Background(), cfg, probe.Options{
		Only:        only,
		Timeout:     timeout,
		Concurrency: effective,
		NoGroups:    noGroups,
		Clock:       clock.Real(),
	})
	if report.Err != nil {
		fmt.Fprintf(e.stderr, "risu: %v\n%s", report.Err, probeUsage)
		return ExitUsage
	}

	if format == formatJSON {
		renderProbeJSON(e.stdout, report)
	} else {
		renderProbeText(e.stdout, report, effective)
	}
	return probeExit(report)
}

// probeExit maps a probe report to cli.md's exit codes: 0 when no probed
// monitor is DOWN, 1 when any is (§19.3). A group's verdict never changes it:
// DEGRADED is group-only and a DOWN group alone does not fail the gate, because
// cli.md's table is stated over monitors.
func probeExit(report probe.Report) int {
	for _, m := range report.Probed {
		if m.State == model.StateDown {
			return ExitFailure
		}
	}
	return ExitOK
}

// renderProbeText writes the text form: the summary line, the D20 probe label,
// a table of monitor results, then one line per group. The group line carries
// the policy and the counts next to the resolved floor and quorum, because a
// group reporting DEGRADED with no threshold shown is not actionable (cli.md).
func renderProbeText(w io.Writer, report probe.Report, concurrency int) {
	fmt.Fprintf(w, "risu: probing %d of %d monitors (concurrency %d)\n",
		len(report.Probed), report.TotalMonitors, concurrency)
	fmt.Fprintln(w, probeResultLabel)
	fmt.Fprintln(w)

	const row = "  %-16s%-11s%-20s%-10s%s\n"
	fmt.Fprintf(w, row, "ID", "STATE", "CLASS", "LATENCY", "DETAIL")
	for _, m := range report.Probed {
		fmt.Fprintf(w, row, fitCell(m.ID, 16), fitCell(string(m.State), 11), fitCell(string(m.Class), 20),
			fitCell(formatLatency(m.Latency), 10), sanitizeCell(m.Detail))
	}

	if len(report.Groups) == 0 {
		return
	}
	fmt.Fprintln(w)
	for _, g := range report.Groups {
		enabled := g.Up + g.Degraded + g.Down + g.Unknown
		counts := fmt.Sprintf("%d of %d UP \u00b7 floor %d, quorum %d", g.Up, enabled, g.Floor, g.Quorum)
		if g.Policy == model.PolicyWeighted {
			// A weighted verdict is decided by weight, not child count, so the
			// text must state the weight sums and their unit (§6.2, §12.1).
			counts = fmt.Sprintf("\u03a3w %d/%d available \u00b7 floor %d, quorum %d (weight units)",
				g.AvailableWeight, g.TotalWeight, g.Floor, g.Quorum)
		}
		fmt.Fprintf(w, row, fitCell(g.ID, 16), fitCell(string(g.State), 11), fitCell(string(g.Policy), 20), "", counts)
	}
}

// formatLatency renders a check latency for the text table: cli.md shows whole
// milliseconds ("12ms"), and a check that never measured a duration (a
// config_error) shows nothing rather than a misleading "0s".
func formatLatency(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if rounded := d.Round(time.Millisecond); rounded > 0 {
		return rounded.String()
	}
	return "<1ms"
}

// probeDocument is the stable `risu probe --format json` document (§19.3,
// cli.md). Its shape is fixed:
//
//	{
//	  "probe": true,
//	  "generated_at": "2026-10-19T12:00:00Z",
//	  "monitors": [
//	    {"id": "db-a", "state": "UP", "result_class": "ok",
//	     "latency_ms": 12, "detail": "", "probed": true}
//	  ],
//	  "groups": [
//	    {"id": "db-cluster", "state": "DEGRADED", "policy": "any",
//	     "degraded_floor": 1, "quorum_threshold": 3,
//	     "children": ["db-a", "db-b", "db-c"]}
//	  ]
//	}
//
// "probe": true is the D20 label in machine-readable form: the document answers
// "what would the tree look like right now", not "what is recorded". Monitors
// and groups are always arrays, never null.
type probeDocument struct {
	Probe       bool               `json:"probe"`
	GeneratedAt time.Time          `json:"generated_at"`
	Monitors    []probeMonitorJSON `json:"monitors"`
	Groups      []probeGroupJSON   `json:"groups"`
}

// probeMonitorJSON is one entry of "monitors".
type probeMonitorJSON struct {
	ID          string  `json:"id"`
	State       string  `json:"state"`
	ResultClass string  `json:"result_class"`
	LatencyMS   float64 `json:"latency_ms"`
	Detail      string  `json:"detail"`
	Probed      bool    `json:"probed"`
}

// probeGroupJSON is one entry of "groups": the resolved verdict, the thresholds
// and membership cli.md fixes, and the weight sums that are the WEIGHTED
// decision inputs (§6.2). The sums are always present, so a weighted verdict
// can be checked instead of looking inconsistent with the child counts.
type probeGroupJSON struct {
	ID              string   `json:"id"`
	State           string   `json:"state"`
	Policy          string   `json:"policy"`
	DegradedFloor   int      `json:"degraded_floor"`
	QuorumThreshold int      `json:"quorum_threshold"`
	Children        []string `json:"children"`
	AvailableWeight int      `json:"available_weight"`
	UnknownWeight   int      `json:"unknown_weight"`
	TotalWeight     int      `json:"total_weight"`
}

// renderProbeJSON writes the stable document above.
func renderProbeJSON(w io.Writer, report probe.Report) {
	out := probeDocument{
		Probe: true,
		// The clock deliberately keeps its wall location (it must not normalise,
		// or a deadline would lose its monotonic reading), so the UTC form this
		// stable document promises is applied here, at serialization.
		GeneratedAt: report.GeneratedAt.UTC(),
		Monitors:    make([]probeMonitorJSON, 0, len(report.Probed)),
		Groups:      make([]probeGroupJSON, 0, len(report.Groups)),
	}
	for _, m := range report.Probed {
		out.Monitors = append(out.Monitors, probeMonitorJSON{
			ID:          m.ID,
			State:       string(m.State),
			ResultClass: string(m.Class),
			LatencyMS:   float64(m.Latency) / float64(time.Millisecond),
			Detail:      m.Detail,
			Probed:      m.Probed,
		})
	}
	for _, g := range report.Groups {
		children := g.Children
		if children == nil {
			children = []string{}
		}
		out.Groups = append(out.Groups, probeGroupJSON{
			ID:              g.ID,
			State:           string(g.State),
			Policy:          string(g.Policy),
			DegradedFloor:   g.Floor,
			QuorumThreshold: g.Quorum,
			Children:        children,
			AvailableWeight: g.AvailableWeight,
			UnknownWeight:   g.UnknownWeight,
			TotalWeight:     g.TotalWeight,
		})
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	// A write failure means stdout is gone; the exit code still reports what the
	// probe found, which is what a pipeline consumer needs.
	_ = enc.Encode(out)
}
