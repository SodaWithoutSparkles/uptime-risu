package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/client"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// The daemon routes the client commands read (§10.2, §8.3.1). They are spelled
// here, not imported from internal/api, because the CLI speaks the wire
// contract and knows the route names directly.
const (
	statePath   = "/api/v1/state"
	historyPath = "/api/v1/history"
)

// watchDefaultInterval is `risuc watch`'s polling interval when --interval is
// not given (cli.md: "Follow state at an interval").
const watchDefaultInterval = 5 * time.Second

// watchSignalsContext is the context `risuc watch` stops on. It is a
// package-level variable so a test can drive the loop without signalling the
// test binary, mirroring risud's daemonSignalsContext seam.
var watchSignalsContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// watchWait blocks for d or until ctx is done, reporting whether the wait
// elapsed. It is a package-level variable so a test can advance the loop
// without sleeping for the real interval.
var watchWait = func(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// connectionFlags is the connection and output surface every daemon-querying
// command shares (cli.md "Connecting to a daemon").
type connectionFlags struct {
	url    string
	token  string
	format string
}

// addConnectionFlags registers --url, --token and --format on fs.
func addConnectionFlags(fs *flag.FlagSet, cf *connectionFlags) {
	fs.StringVar(&cf.url, "url", "", "daemon URL (default: $RISU_URL, then ~/.config/risu/client.toml)")
	fs.StringVar(&cf.token, "token", "", "read-only bearer token (default: $RISU_TOKEN, then ~/.config/risu/client.toml)")
	fs.StringVar(&cf.format, "format", formatText, "output format: text or json")
}

// splitCommandArgs separates interleaved flags from positional arguments.
//
// cli.md writes `risuc uptime db-cluster --format json` — a positional followed
// by flags — which the standard flag package alone cannot parse: it stops at
// the first non-flag. valueFlags names the flags that consume the following
// argument; every other flag is treated as boolean.
func splitCommandArgs(args []string, valueFlags map[string]bool) (flags, positional []string) {
	for i := 0; i < len(args); {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			positional = append(positional, a)
			i++
			continue
		}
		name := strings.TrimLeft(a, "-")
		flags = append(flags, a)
		if strings.IndexByte(name, '=') < 0 && valueFlags[name] && i+1 < len(args) {
			flags = append(flags, args[i+1])
			i += 2
			continue
		}
		i++
	}
	return flags, positional
}

// clientValueFlags is the set of value-taking flags of every client command. A
// single set is safe: none of these names is a boolean flag anywhere.
var clientValueFlags = map[string]bool{
	"url": true, "token": true, "format": true, "from": true, "to": true, "interval": true,
	"state": true, "resource": true, "limit": true, "kind": true, "for": true, "reason": true,
}

// leadingClientGlobals peels a leading run of --url/--token flags. cli.md's
// "Connecting to a daemon" example writes them before the command
// (`risuc --url URL --token T summary`); the per-command synopsis writes them
// after. Both orders are accepted, and the peeled flags are folded into the
// command's own argument list.
func leadingClientGlobals(args []string) (globals, rest []string) {
	i := 0
	for i < len(args) {
		a := args[i]
		name := strings.TrimLeft(a, "-")
		if !strings.HasPrefix(a, "-") || !(strings.HasPrefix(name, "url") || strings.HasPrefix(name, "token")) {
			break
		}
		if strings.IndexByte(name, '=') >= 0 {
			globals = append(globals, a)
			i++
			continue
		}
		if name != "url" && name != "token" {
			break
		}
		globals = append(globals, a)
		if i+1 < len(args) {
			globals = append(globals, args[i+1])
			i += 2
			continue
		}
		i++
	}
	return globals, args[i:]
}

// clientEnv adapts this invocation's environment to the client's resolution
// tiers: $RISU_URL/$RISU_TOKEN and ~/.config/risu/client.toml.
func (e env) clientEnv() client.Env {
	home := e.getenv("HOME")
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	return client.Env{
		LookupEnv: func(key string) (string, bool) {
			v := e.getenv(key)
			return v, v != ""
		},
		HomeDir:  home,
		ReadFile: os.ReadFile,
	}
}

// openDaemon resolves the endpoint and builds a client, or returns the
// resolution error (an unresolved URL). The CLI maps either failure to exit 3.
func (e env) openDaemon(prog string, cf connectionFlags) (*client.Client, int, bool) {
	_, c, err := client.Resolve(client.Config{URL: cf.url, Token: cf.token}, e.clientEnv())
	if err != nil {
		fmt.Fprintf(e.stderr, "%s: %v\n", prog, err)
		return nil, ExitAuth, false
	}
	return c, ExitOK, true
}

// Auth diagnostics (§16 Phase 6, cli.md "Exit codes"). They are worded once
// here so every command answers a 401 and a 403 identically.
const (
	msgAuthRequired = "authentication required (--token, $RISU_TOKEN or client.toml)"
	msgForbidden    = "forbidden: token lacks the required permission"
)

// clientError maps one client failure to cli.md's exit code and prints exactly
// one diagnostic. Every daemon-querying command shares it, so a 401 and a 403
// cannot drift between `risu status`, `risu incidents` and `risuc`:
//
//   - 401 -> 3, "authentication required (--token, $RISU_TOKEN or client.toml)"
//   - 403 -> 3, "forbidden: token lacks the required permission"
//   - 404 -> 1 (unknown resource), unchanged
//   - 400 -> 2 (bad query), unchanged
//   - any transport, timeout or malformed-response failure -> 3
//
// The response body is never printed: it is daemon-controlled text (§10.1).
func (e env) clientError(err error) int {
	switch client.StatusCode(err) {
	case http.StatusUnauthorized:
		fmt.Fprintln(e.stderr, msgAuthRequired)
		return ExitAuth
	case http.StatusForbidden:
		fmt.Fprintln(e.stderr, msgForbidden)
		return ExitAuth
	}

	fmt.Fprintln(e.stderr, err)
	switch client.StatusCode(err) {
	case http.StatusNotFound:
		return ExitFailure
	case http.StatusBadRequest:
		return ExitUsage
	}
	return ExitAuth
}

// fetchSnapshot reads /api/v1/state once, returning both the decoded snapshot
// and its raw bytes. The raw bytes back `--format json`, which must republish
// the daemon's document rather than a re-serialisation of it.
func fetchSnapshot(ctx context.Context, c *client.Client) (client.Snapshot, json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.Get(ctx, statePath, nil, &raw); err != nil {
		return client.Snapshot{}, nil, err
	}
	var snap client.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return client.Snapshot{}, raw, err
	}
	return snap, raw, nil
}

// writeRawJSON republishes a raw daemon document with a single trailing
// newline, so JSON output is byte-for-byte the API document (scriptability).
func writeRawJSON(w io.Writer, raw []byte) {
	fmt.Fprintln(w, strings.TrimRight(string(raw), " \t\r\n"))
}

// findMonitor and findGroup locate a resource in a snapshot (§10.2).
func findMonitor(snap client.Snapshot, id string) (client.Monitor, bool) {
	for _, m := range snap.Monitors {
		if m.ID == id {
			return m, true
		}
	}
	return client.Monitor{}, false
}

func findGroup(snap client.Snapshot, id string) (client.Group, bool) {
	for _, g := range snap.Groups {
		if g.ID == id {
			return g, true
		}
	}
	return client.Group{}, false
}

// ---------------------------------------------------------------------------
// status
// ---------------------------------------------------------------------------

// runStatus implements `risu status` and `risuc status` (§19.4, §19.5): the
// current snapshot, flat or as a group tree.
func runStatus(e env, prog string, args []string) int {
	usage := fmt.Sprintf("usage: %s status [--url URL] [--token TOKEN] [--format text|json] [--tree]\n", prog)

	fs := flag.NewFlagSet(prog+" status", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }

	var cf connectionFlags
	addConnectionFlags(fs, &cf)
	var tree bool
	fs.BoolVar(&tree, "tree", false, "render groups nested over their members")

	flags, positional := splitCommandArgs(args, clientValueFlags)
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(positional) > 0 {
		fmt.Fprintf(e.stderr, "%s: unexpected argument %q\n%s", prog, positional[0], usage)
		return ExitUsage
	}
	if cf.format != formatText && cf.format != formatJSON {
		fmt.Fprintf(e.stderr, "%s: unknown format %q, expected %s or %s\n%s", prog, cf.format, formatText, formatJSON, usage)
		return ExitUsage
	}

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	snap, raw, err := fetchSnapshot(context.Background(), c)
	if err != nil {
		return e.clientError(err)
	}

	if cf.format == formatJSON {
		writeRawJSON(e.stdout, raw)
		return ExitOK
	}
	if tree {
		renderStatusTree(e.stdout, snap)
	} else {
		renderStatusFlat(e.stdout, snap)
	}
	return ExitOK
}

// renderStatusFlat writes the flat list cli.md fixes: one row per monitor with
// ID/STATE/CLASS/LATENCY/LAST CHECK/NEXT CHECK/ERROR, then one line per group
// carrying its policy and child counts.
func renderStatusFlat(w io.Writer, snap client.Snapshot) {
	fmt.Fprintln(w, statusRow("  %-16s%-11s%-20s%-10s%-22s%-22s%s",
		"ID", "STATE", "CLASS", "LATENCY", "LAST CHECK", "NEXT CHECK", "ERROR"))
	for _, m := range snap.Monitors {
		fmt.Fprintln(w, statusRow("  %-16s%-11s%-20s%-10s%-22s%-22s%s",
			fitCell(m.ID, 16), fitCell(m.State, 11), fitCell(m.ResultClass, 20), fitCell(monitorLatency(m), 10),
			fitCell(timestamp(m.LastCheckAt), 22), fitCell(timestamp(m.NextCheckAt), 22), sanitizeCell(m.Error)))
	}
	for _, g := range snap.Groups {
		fmt.Fprintln(w, statusRow("  %-16s%-11s%-14s%s",
			fitCell(g.ID, 16), fitCell(g.State, 11), fitCell(g.Policy, 14), groupCounts(g)))
	}
}

// renderStatusTree nests groups over their members. A resource that is a child
// of more than one group is shared; it is rendered under each parent and
// marked, while its subtree is expanded only once so a shared group does not
// duplicate the whole tree.
func renderStatusTree(w io.Writer, snap client.Snapshot) {
	monitors := make(map[string]client.Monitor, len(snap.Monitors))
	for _, m := range snap.Monitors {
		monitors[m.ID] = m
	}
	groups := make(map[string]client.Group, len(snap.Groups))
	for _, g := range snap.Groups {
		groups[g.ID] = g
	}
	parents := parentCounts(snap)
	expanded := map[string]bool{}

	var walk func(id string, depth int, onPath map[string]bool)
	walk = func(id string, depth int, onPath map[string]bool) {
		indent := strings.Repeat("  ", depth)
		mark := ""
		if parents[id] > 1 {
			mark = " [shared]"
		}
		if m, ok := monitors[id]; ok {
			body := fmt.Sprintf("%-16s%-11s%-20s%s", fitCell(m.ID, 16), fitCell(m.State, 11), fitCell(m.ResultClass, 20), monitorDetail(m))
			fmt.Fprintln(w, indent+strings.TrimRight(body, " ")+mark)
			return
		}
		g, ok := groups[id]
		if !ok {
			return
		}
		body := fmt.Sprintf("%-16s%-11s%-20s%s", fitCell(g.ID, 16), fitCell(g.State, 11), fitCell(g.Policy, 20), groupCounts(g))
		fmt.Fprintln(w, indent+strings.TrimRight(body, " ")+mark)
		if expanded[id] {
			return
		}
		expanded[id] = true
		childPath := make(map[string]bool, len(onPath)+1)
		for k := range onPath {
			childPath[k] = true
		}
		childPath[id] = true
		for _, child := range g.Children {
			if childPath[child] {
				continue
			}
			walk(child, depth+1, childPath)
		}
	}

	for _, m := range snap.Monitors {
		if parents[m.ID] == 0 {
			walk(m.ID, 0, map[string]bool{})
		}
	}
	for _, g := range snap.Groups {
		if parents[g.ID] == 0 {
			walk(g.ID, 0, map[string]bool{})
		}
	}
}

// parentCounts counts, per resource id, how many groups name it as a child.
// Zero means a root; more than one means shared.
func parentCounts(snap client.Snapshot) map[string]int {
	counts := make(map[string]int)
	for _, g := range snap.Groups {
		for _, child := range g.Children {
			counts[child]++
		}
	}
	return counts
}

// statusRow renders one row and strips the padding that would otherwise trail
// past an empty last column.
func statusRow(format string, args ...any) string {
	return strings.TrimRight(fmt.Sprintf(format, args...), " ")
}

// fitCell renders s in a fixed-width text-table column. A value that fits is
// padded to width, exactly as the %-Ns verbs did; a longer one is truncated to
// width-1 runes plus an ellipsis, so it can never push the following columns
// right. Widths are counted in runes because the tables carry UTF-8 ("·", "—",
// and the ellipsis itself). JSON output never passes through this helper: a
// machine-readable document always carries the full value.
func fitCell(s string, width int) string {
	if width <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= width {
		return s + strings.Repeat(" ", width-len(runes))
	}
	if width == 1 {
		return "\u2026"
	}
	return string(runes[:width-1]) + "\u2026"
}

// monitorLatency renders a monitor's latency, or nothing when it never measured
// one (a config_error has no duration).
func monitorLatency(m client.Monitor) string {
	if m.LatencyMS <= 0 {
		return ""
	}
	return formatLatency(time.Duration(m.LatencyMS) * time.Millisecond)
}

// timestamp renders a nullable timestamp: "-" is absent, never a zero time.
func timestamp(p *string) string {
	if p == nil || *p == "" {
		return "-"
	}
	return *p
}

// monitorDetail is the tree's trailing detail: latency, then the bounded error.
func monitorDetail(m client.Monitor) string {
	var parts []string
	if l := monitorLatency(m); l != "" {
		parts = append(parts, l)
	}
	if m.Error != "" {
		parts = append(parts, sanitizeCell(m.Error))
	}
	return strings.Join(parts, "  ")
}

// groupCounts is the counting verdict cli.md shows next to a group: how many
// enabled children are UP, and the floor and quorum that decided the state.
func groupCounts(g client.Group) string {
	enabled := g.UpChildren + g.DegradedChildren + g.DownChildren + g.UnknownChildren
	return fmt.Sprintf("%d of %d UP \u00b7 floor %d, quorum %d",
		g.UpChildren, enabled, g.DegradedFloor, g.QuorumThreshold)
}

// ---------------------------------------------------------------------------
// get
// ---------------------------------------------------------------------------

// runGet implements `risu get ID` and `risuc get ID` (§19.4, §19.5): one
// monitor or group from the snapshot. An unknown id is a runtime failure
// (exit 1); an unreachable daemon is exit 3.
func runGet(e env, prog string, args []string) int {
	usage := fmt.Sprintf("usage: %s get ID [--url URL] [--token TOKEN] [--format text|json]\n", prog)

	fs := flag.NewFlagSet(prog+" get", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }

	var cf connectionFlags
	addConnectionFlags(fs, &cf)

	flags, positional := splitCommandArgs(args, clientValueFlags)
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(positional) != 1 {
		fmt.Fprintf(e.stderr, "%s: get requires exactly one resource ID\n%s", prog, usage)
		return ExitUsage
	}
	if cf.format != formatText && cf.format != formatJSON {
		fmt.Fprintf(e.stderr, "%s: unknown format %q, expected %s or %s\n%s", prog, cf.format, formatText, formatJSON, usage)
		return ExitUsage
	}
	id := positional[0]

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	snap, _, err := fetchSnapshot(context.Background(), c)
	if err != nil {
		return e.clientError(err)
	}

	if m, found := findMonitor(snap, id); found {
		if cf.format == formatJSON {
			renderObjectJSON(e.stdout, m)
		} else {
			renderMonitorDetail(e.stdout, m)
		}
		return ExitOK
	}
	if g, found := findGroup(snap, id); found {
		if cf.format == formatJSON {
			renderObjectJSON(e.stdout, g)
		} else {
			renderGroupDetail(e.stdout, g)
		}
		return ExitOK
	}
	fmt.Fprintf(e.stderr, "%s: unknown resource %q\n", prog, id)
	return ExitFailure
}

// renderMonitorDetail writes one monitor's fields, one per line.
func renderMonitorDetail(w io.Writer, m client.Monitor) {
	fmt.Fprintln(w, m.ID)
	fmt.Fprintf(w, "  state:        %s\n", m.State)
	fmt.Fprintf(w, "  class:        %s\n", m.ResultClass)
	fmt.Fprintf(w, "  latency:      %s\n", orDash(monitorLatency(m)))
	fmt.Fprintf(w, "  last check:   %s\n", timestamp(m.LastCheckAt))
	fmt.Fprintf(w, "  next check:   %s\n", timestamp(m.NextCheckAt))
	fmt.Fprintf(w, "  scheduler lag: %dms\n", m.SchedulerLagMS)
	fmt.Fprintf(w, "  enabled:      %t\n", m.Enabled)
	fmt.Fprintf(w, "  published:    %t\n", m.Published)
	fmt.Fprintf(w, "  error:        %s\n", orDash(sanitizeCell(m.Error)))
}

// renderGroupDetail writes one group's fields: its policy, the floor and
// quorum that decided the state, the child counts and the membership (§12.1).
func renderGroupDetail(w io.Writer, g client.Group) {
	fmt.Fprintln(w, g.ID)
	fmt.Fprintf(w, "  state:             %s\n", g.State)
	fmt.Fprintf(w, "  policy:            %s\n", g.Policy)
	fmt.Fprintf(w, "  degraded floor:    %d\n", g.DegradedFloor)
	fmt.Fprintf(w, "  quorum threshold:  %d\n", g.QuorumThreshold)
	fmt.Fprintf(w, "  tolerate degraded: %s\n", tolerate(g.Policy, g.Tolerate))
	fmt.Fprintf(w, "  children:          %d up, %d degraded, %d down, %d unknown\n",
		g.UpChildren, g.DegradedChildren, g.DownChildren, g.UnknownChildren)
	fmt.Fprintf(w, "  config generation: %d\n", g.ConfigGeneration)
	fmt.Fprintf(w, "  members:           %s\n", strings.Join(g.Children, ", "))
}

// renderObjectJSON re-encodes one snapshot object with the API's key names.
func renderObjectJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// orDash renders an empty diagnostic as "-" so "none" is visible.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// tolerate renders the null-able degraded budget. null is an omitted key:
// unlimited for every policy except ANY, whose policy default is 0 (§6.2,
// §6.4). An explicit 0 is therefore not the same as an omission under ALL,
// QUORUM and WEIGHTED.
func tolerate(policy string, v *int) string {
	if v == nil {
		if policy == string(model.PolicyAny) {
			return "0 (default for any)"
		}
		return "unlimited (default)"
	}
	return fmt.Sprintf("%d", *v)
}

// ---------------------------------------------------------------------------
// history / uptime
// ---------------------------------------------------------------------------

// runHistory implements `risu history ID` and `risuc uptime ID` (§19.4,
// §19.5). The resource's kind is resolved from the snapshot — one extra read —
// rather than guessed from the id, because the monitor and group id spaces are
// separate (§4.4).
//
// The text form ALWAYS prints coverage, max_observation_gap and the covered-time
// denominator next to availability (§8.3.1): an availability number without
// them is the failure that section exists to prevent.
func runHistory(e env, prog string, args []string) int {
	cmd := "history"
	if prog == "risuc" {
		cmd = "uptime"
	}
	usage := fmt.Sprintf("usage: %s %s ID [--url URL] [--token TOKEN] [--from RFC3339] [--to RFC3339] [--format text|json]\n", prog, cmd)

	fs := flag.NewFlagSet(prog+" "+cmd, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }

	var cf connectionFlags
	addConnectionFlags(fs, &cf)
	var from, to string
	fs.StringVar(&from, "from", "", "window start (RFC 3339; default: the API's 24h)")
	fs.StringVar(&to, "to", "", "window end (RFC 3339; default: now)")

	flags, positional := splitCommandArgs(args, clientValueFlags)
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(positional) != 1 {
		fmt.Fprintf(e.stderr, "%s: %s requires exactly one resource ID\n%s", prog, cmd, usage)
		return ExitUsage
	}
	if cf.format != formatText && cf.format != formatJSON {
		fmt.Fprintf(e.stderr, "%s: unknown format %q, expected %s or %s\n%s", prog, cf.format, formatText, formatJSON, usage)
		return ExitUsage
	}
	// A malformed timestamp is a usage error here, before any request is made;
	// the daemon would answer 400 for the same input, and failing fast makes
	// the exit code independent of whether the daemon is up.
	if _, err := normaliseTime(from); err != nil {
		fmt.Fprintf(e.stderr, "%s: --from: %v\n%s", prog, err, usage)
		return ExitUsage
	}
	if _, err := normaliseTime(to); err != nil {
		fmt.Fprintf(e.stderr, "%s: --to: %v\n%s", prog, err, usage)
		return ExitUsage
	}
	id := positional[0]

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	ctx := context.Background()
	snap, _, err := fetchSnapshot(ctx, c)
	if err != nil {
		return e.clientError(err)
	}
	kind := ""
	if _, found := findMonitor(snap, id); found {
		kind = string(model.KindMonitor)
	} else if _, found := findGroup(snap, id); found {
		kind = string(model.KindGroup)
	} else {
		fmt.Fprintf(e.stderr, "%s: unknown resource %q\n", prog, id)
		return ExitFailure
	}

	q := url.Values{"resource": {id}, "kind": {kind}}
	if from != "" {
		q.Set("from", from)
	}
	if to != "" {
		q.Set("to", to)
	}

	var raw json.RawMessage
	if err := c.Get(ctx, historyPath, q, &raw); err != nil {
		return e.clientError(err)
	}
	if cf.format == formatJSON {
		writeRawJSON(e.stdout, raw)
		return ExitOK
	}
	var h client.History
	if err := json.Unmarshal(raw, &h); err != nil {
		fmt.Fprintf(e.stderr, "%s: decode history response: %v\n", prog, err)
		return ExitAuth
	}
	fmt.Fprintln(e.stdout, historyLine(h))
	return ExitOK
}

// normaliseTime validates an optional RFC 3339 flag value.
func normaliseTime(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("want RFC 3339, got %q", raw)
	}
	return t.UTC(), nil
}

// historyLine is the one-line availability report cli.md fixes. Availability,
// coverage, the gap and the covered-time denominator are always printed
// together; a null availability prints "no evidence" rather than 0%.
func historyLine(h client.History) string {
	availability := "no evidence"
	if h.Availability != nil {
		availability = fmt.Sprintf("%.2f%% up", *h.Availability*100)
	}
	return fmt.Sprintf("%s  %s over %s \u00b7 coverage %.1f%% \u00b7 max gap %s \u00b7 %s \u00b7 covered %ds",
		h.Resource.ID,
		availability,
		windowDuration(h.Window),
		h.Coverage*100,
		humanGapSeconds(h.MaxObservationGapSeconds),
		plural(h.Observations, "observation"),
		h.CoveredSeconds,
	)
}

// windowDuration renders the query window the way cli.md writes it ("30d"),
// falling back to hours/minutes/seconds for a sub-day window.
func windowDuration(w client.Window) string {
	from, errFrom := time.Parse(time.RFC3339, w.From)
	to, errTo := time.Parse(time.RFC3339, w.To)
	if errFrom != nil || errTo != nil {
		return w.From + ".." + w.To
	}
	secs := int64(to.Sub(from) / time.Second)
	if secs <= 0 {
		return "0s"
	}
	if secs%86400 == 0 {
		return fmt.Sprintf("%dd", secs/86400)
	}
	return humanGapSeconds(secs)
}

// humanGapSeconds renders a duration given in seconds. It stays in hours for a
// day-long gap — cli.md writes "max gap 24h", not "1d" — and drops zero
// components.
func humanGapSeconds(secs int64) string {
	switch {
	case secs >= 3600:
		h := secs / 3600
		m := (secs % 3600) / 60
		s := secs % 60
		out := fmt.Sprintf("%dh", h)
		if m != 0 {
			out += fmt.Sprintf("%dm", m)
		}
		if s != 0 {
			out += fmt.Sprintf("%ds", s)
		}
		return out
	case secs >= 60:
		m := secs / 60
		s := secs % 60
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm%ds", m, s)
	default:
		return fmt.Sprintf("%ds", secs)
	}
}

// ---------------------------------------------------------------------------
// summary
// ---------------------------------------------------------------------------

// summaryCounts is `risuc summary`'s tally over the snapshot's monitors.
type summaryCounts struct {
	Monitors int `json:"monitors"`
	Up       int `json:"up"`
	Degraded int `json:"degraded"`
	Down     int `json:"down"`
	Unknown  int `json:"unknown"`
}

// runSummary implements `risuc summary` (§19.5): one line of monitor counts,
// the intended single-line integration point.
func runSummary(e env, prog string, args []string) int {
	usage := fmt.Sprintf("usage: %s summary [--url URL] [--token TOKEN] [--format text|json]\n", prog)

	fs := flag.NewFlagSet(prog+" summary", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }

	var cf connectionFlags
	addConnectionFlags(fs, &cf)

	flags, positional := splitCommandArgs(args, clientValueFlags)
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(positional) > 0 {
		fmt.Fprintf(e.stderr, "%s: unexpected argument %q\n%s", prog, positional[0], usage)
		return ExitUsage
	}
	if cf.format != formatText && cf.format != formatJSON {
		fmt.Fprintf(e.stderr, "%s: unknown format %q, expected %s or %s\n%s", prog, cf.format, formatText, formatJSON, usage)
		return ExitUsage
	}

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	snap, _, err := fetchSnapshot(context.Background(), c)
	if err != nil {
		return e.clientError(err)
	}

	counts := countStates(snap)
	if cf.format == formatJSON {
		renderObjectJSON(e.stdout, counts)
		return ExitOK
	}
	fmt.Fprintln(e.stdout, summaryLine(counts))
	return ExitOK
}

// countStates tallies the snapshot's monitors by state.
func countStates(snap client.Snapshot) summaryCounts {
	c := summaryCounts{Monitors: len(snap.Monitors)}
	for _, m := range snap.Monitors {
		switch model.State(m.State) {
		case model.StateUp:
			c.Up++
		case model.StateDegraded:
			c.Degraded++
		case model.StateDown:
			c.Down++
		case model.StateUnknown:
			c.Unknown++
		}
	}
	return c
}

// summaryLine is cli.md's exact single line. UNKNOWN is appended only when it
// is non-zero, so the documented three-count form is unchanged for a healthy
// probe while a probe that cannot observe still says so.
func summaryLine(c summaryCounts) string {
	line := fmt.Sprintf("%s: %d UP, %d DEGRADED, %d DOWN", plural(c.Monitors, "monitor"), c.Up, c.Degraded, c.Down)
	if c.Unknown > 0 {
		line += fmt.Sprintf(", %d UNKNOWN", c.Unknown)
	}
	return line
}

// ---------------------------------------------------------------------------
// watch
// ---------------------------------------------------------------------------

// runWatch implements `risuc watch` (§19.5): poll the snapshot at an interval,
// printing it when it first arrives and again whenever it changes, until
// SIGINT/SIGTERM.
func runWatch(e env, prog string, args []string) int {
	usage := fmt.Sprintf("usage: %s watch [--url URL] [--token TOKEN] [--interval D] [--format text|json]\n", prog)

	fs := flag.NewFlagSet(prog+" watch", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }

	var cf connectionFlags
	addConnectionFlags(fs, &cf)
	interval := watchDefaultInterval
	fs.DurationVar(&interval, "interval", watchDefaultInterval, "poll interval, e.g. 5s")

	flags, positional := splitCommandArgs(args, clientValueFlags)
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(positional) > 0 {
		fmt.Fprintf(e.stderr, "%s: unexpected argument %q\n%s", prog, positional[0], usage)
		return ExitUsage
	}
	if cf.format != formatText && cf.format != formatJSON {
		fmt.Fprintf(e.stderr, "%s: unknown format %q, expected %s or %s\n%s", prog, cf.format, formatText, formatJSON, usage)
		return ExitUsage
	}
	if providedFlags(fs)["interval"] && interval <= 0 {
		fmt.Fprintf(e.stderr, "%s: --interval must be a positive duration such as 5s, got %s\n%s", prog, interval, usage)
		return ExitUsage
	}

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	ctx, stop := watchSignalsContext()
	defer stop()

	first := true
	previous := ""
	for {
		snap, raw, err := fetchSnapshot(ctx, c)
		if err != nil {
			if ctx.Err() != nil {
				return ExitOK
			}
			return e.clientError(err)
		}
		var rendered string
		if cf.format == formatJSON {
			rendered = string(raw)
			if rendered != previous {
				writeRawJSON(e.stdout, raw)
			}
		} else {
			var b strings.Builder
			renderStatusFlat(&b, snap)
			rendered = b.String()
			if first || rendered != previous {
				fmt.Fprint(e.stdout, rendered)
			}
		}
		previous = rendered
		first = false
		if !watchWait(ctx, interval) {
			return ExitOK
		}
	}
}

// providedFlags reports which flags the caller actually set, so a flag's zero
// value can mean "unset" rather than "invalid" (the same distinction
// `risu probe` makes for --timeout and --concurrency).
func providedFlags(fs *flag.FlagSet) map[string]bool {
	provided := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { provided[f.Name] = true })
	return provided
}
