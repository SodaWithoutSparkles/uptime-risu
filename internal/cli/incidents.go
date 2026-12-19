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
	"strconv"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/client"
)

// The incident and silence routes (§9.1, §10.2). The CLI speaks the wire
// contract directly, as it does for state and history.
const (
	incidentsPath   = "/api/v1/incidents"
	incidentPath    = "/api/v1/incidents/%d"
	acknowledgePath = "/api/v1/incidents/%d/acknowledge"
	silencesPath    = "/api/v1/alerts/silences"
	silencePath     = "/api/v1/alerts/silence"
	silenceIDPath   = "/api/v1/alerts/silences/%d"
)

// incidentListFormat is the fixed row cli.md's incident list describes:
// ID, open/resolved, resource, opened, duration, ack, class, result class. The
// CLASS field is wide enough for the longest result class, target_unreachable.
const incidentListFormat = "  %-6s%-10s%-18s%-22s%-12s%-22s%-20s%s"

// silenceListFormat is the active-silence listing.
const silenceListFormat = "  %-6s%-18s%-22s%-22s%-7s%s"

// runIncidents implements `risu incidents`, `risu incidents show ID` and
// `risu incidents ack ID`. The bare form lists incidents; cli.md's two
// subcommands are the first positional argument.
func runIncidents(e env, prog string, args []string) int {
	_, positional := splitCommandArgs(args, clientValueFlags)
	if len(positional) > 0 {
		switch positional[0] {
		case "show":
			return runIncidentShow(e, prog, args)
		case "ack":
			return runIncidentAck(e, prog, args)
		}
	}
	return runIncidentList(e, prog, args)
}

// runIncidentList implements `risu incidents [--state] [--resource] [--limit]`.
// It is a read: any failure maps through cli.md's exit codes.
func runIncidentList(e env, prog string, args []string) int {
	usage := fmt.Sprintf(
		"usage: %s incidents [--state open|resolved] [--resource ID] [--limit N] [--format text|json]\n", prog)

	fs := flag.NewFlagSet(prog+" incidents", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }

	var cf connectionFlags
	addConnectionFlags(fs, &cf)
	var state, resource string
	var limit int
	fs.StringVar(&state, "state", "", "filter: open or resolved")
	fs.StringVar(&resource, "resource", "", "filter to one resource ID")
	fs.IntVar(&limit, "limit", 0, "maximum incidents (daemon default 100, max 1000)")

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
	if state != "" && state != "open" && state != "resolved" {
		fmt.Fprintf(e.stderr, "%s: unknown state %q, expected open or resolved\n%s", prog, state, usage)
		return ExitUsage
	}
	if providedFlags(fs)["limit"] && limit <= 0 {
		fmt.Fprintf(e.stderr, "%s: --limit must be a positive integer, got %d\n%s", prog, limit, usage)
		return ExitUsage
	}

	q := url.Values{}
	if state != "" {
		q.Set("state", state)
	}
	if resource != "" {
		q.Set("resource", resource)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	var raw json.RawMessage
	if err := c.Get(context.Background(), incidentsPath, q, &raw); err != nil {
		return e.clientError(err)
	}
	if cf.format == formatJSON {
		writeRawJSON(e.stdout, raw)
		return ExitOK
	}
	var list client.IncidentList
	if err := json.Unmarshal(raw, &list); err != nil {
		fmt.Fprintf(e.stderr, "%s: decode incident list: %v\n", prog, err)
		return ExitAuth
	}
	renderIncidentList(e.stdout, list)
	return ExitOK
}

// runIncidentShow implements `risu incidents show ID`: the full incident
// document, including resolution and acknowledgement timestamps.
func runIncidentShow(e env, prog string, args []string) int {
	usage := fmt.Sprintf("usage: %s incidents show ID [--format text|json]\n", prog)

	cf, id, code, ok := parseIncidentTarget(e, prog, usage, args, "show")
	if !ok {
		return code
	}

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	var raw json.RawMessage
	if err := c.Get(context.Background(), fmt.Sprintf(incidentPath, id), nil, &raw); err != nil {
		return e.clientError(err)
	}
	if cf.format == formatJSON {
		writeRawJSON(e.stdout, raw)
		return ExitOK
	}
	var inc client.Incident
	if err := json.Unmarshal(raw, &inc); err != nil {
		fmt.Fprintf(e.stderr, "%s: decode incident %d: %v\n", prog, id, err)
		return ExitAuth
	}
	renderIncidentDetail(e.stdout, inc)
	return ExitOK
}

// runIncidentAck implements `risu incidents ack ID`: POST acknowledge, then
// print the updated incident.
func runIncidentAck(e env, prog string, args []string) int {
	usage := fmt.Sprintf("usage: %s incidents ack ID [--format text|json]\n", prog)

	cf, id, code, ok := parseIncidentTarget(e, prog, usage, args, "ack")
	if !ok {
		return code
	}

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	var raw json.RawMessage
	if err := c.Do(context.Background(), http.MethodPost, fmt.Sprintf(acknowledgePath, id), nil, nil, &raw); err != nil {
		return e.clientError(err)
	}
	if cf.format == formatJSON {
		if len(strings.TrimSpace(string(raw))) > 0 {
			writeRawJSON(e.stdout, raw)
		}
		return ExitOK
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		fmt.Fprintf(e.stdout, "incident %d acknowledged\n", id)
		return ExitOK
	}
	var inc client.Incident
	if err := json.Unmarshal(raw, &inc); err != nil {
		fmt.Fprintf(e.stderr, "%s: decode incident %d: %v\n", prog, id, err)
		return ExitAuth
	}
	renderIncidentDetail(e.stdout, inc)
	return ExitOK
}

// parseIncidentTarget parses the shared flags and the single incident ID of
// show and ack. The subcommand word stays in the positional list — flags may
// be interleaved anywhere, including the leading --url/--token run — so the
// expected shape is exactly `show ID` / `ack ID`. Validation happens before
// openDaemon, so a usage error does not depend on whether a daemon is
// reachable.
func parseIncidentTarget(e env, prog, usage string, args []string, sub string) (connectionFlags, int64, int, bool) {
	fs := flag.NewFlagSet(prog+" incidents "+sub, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }

	var cf connectionFlags
	addConnectionFlags(fs, &cf)

	flags, positional := splitCommandArgs(args, clientValueFlags)
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cf, 0, ExitOK, false
		}
		return cf, 0, ExitUsage, false
	}
	if len(positional) != 2 || positional[0] != sub {
		fmt.Fprintf(e.stderr, "%s: incidents %s requires exactly one incident ID\n%s", prog, sub, usage)
		return cf, 0, ExitUsage, false
	}
	if cf.format != formatText && cf.format != formatJSON {
		fmt.Fprintf(e.stderr, "%s: unknown format %q, expected %s or %s\n%s", prog, cf.format, formatText, formatJSON, usage)
		return cf, 0, ExitUsage, false
	}
	id, err := parseCommandID("incident", positional[1])
	if err != nil {
		fmt.Fprintf(e.stderr, "%s: %v\n%s", prog, err, usage)
		return cf, 0, ExitUsage, false
	}
	return cf, id, ExitOK, true
}

// ---------------------------------------------------------------------------
// silences
// ---------------------------------------------------------------------------

// runSilences implements `risu silence`, `risu silence add ID` and
// `risu silence remove ID`.
func runSilences(e env, prog string, args []string) int {
	_, positional := splitCommandArgs(args, clientValueFlags)
	if len(positional) > 0 {
		switch positional[0] {
		case "add":
			return runSilenceAdd(e, prog, args)
		case "remove":
			return runSilenceRemove(e, prog, args)
		}
	}
	return runSilenceList(e, prog, args)
}

// runSilenceList lists the currently active silences.
func runSilenceList(e env, prog string, args []string) int {
	usage := fmt.Sprintf("usage: %s silence [--format text|json]\n", prog)

	fs := flag.NewFlagSet(prog+" silence", flag.ContinueOnError)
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
	q := url.Values{"active": {"true"}}
	var raw json.RawMessage
	if err := c.Get(context.Background(), silencesPath, q, &raw); err != nil {
		return e.clientError(err)
	}
	if cf.format == formatJSON {
		writeRawJSON(e.stdout, raw)
		return ExitOK
	}
	var list client.SilenceList
	if err := json.Unmarshal(raw, &list); err != nil {
		fmt.Fprintf(e.stderr, "%s: decode silence list: %v\n", prog, err)
		return ExitAuth
	}
	renderSilenceList(e.stdout, list)
	return ExitOK
}

// silenceRequest is POST /api/v1/alerts/silence. Duration is a Go duration
// string ("1h"); the daemon turns it into the exclusive until timestamp.
type silenceRequest struct {
	Resource string `json:"resource"`
	Kind     string `json:"kind"`
	Duration string `json:"duration"`
	Reason   string `json:"reason,omitempty"`
}

// runSilenceAdd posts one silence and prints the created document.
func runSilenceAdd(e env, prog string, args []string) int {
	usage := fmt.Sprintf(
		"usage: %s silence add ID [--kind monitor|group] [--for DURATION] [--reason TEXT] [--format text|json]\n", prog)

	fs := flag.NewFlagSet(prog+" silence add", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }

	var cf connectionFlags
	addConnectionFlags(fs, &cf)
	kind := "monitor"
	var forRaw, reason string
	fs.StringVar(&kind, "kind", "monitor", "resource kind: monitor or group")
	fs.StringVar(&forRaw, "for", "", "silence duration, e.g. 1h (required)")
	fs.StringVar(&reason, "reason", "", "why the silence exists")

	flags, positional := splitCommandArgs(args, clientValueFlags)
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(positional) != 2 || positional[0] != "add" {
		fmt.Fprintf(e.stderr, "%s: silence add requires exactly one resource ID\n%s", prog, usage)
		return ExitUsage
	}
	resource := positional[1]
	if cf.format != formatText && cf.format != formatJSON {
		fmt.Fprintf(e.stderr, "%s: unknown format %q, expected %s or %s\n%s", prog, cf.format, formatText, formatJSON, usage)
		return ExitUsage
	}
	if kind != "monitor" && kind != "group" {
		fmt.Fprintf(e.stderr, "%s: unknown kind %q, expected monitor or group\n%s", prog, kind, usage)
		return ExitUsage
	}
	if forRaw == "" {
		fmt.Fprintf(e.stderr, "%s: --for is required\n%s", prog, usage)
		return ExitUsage
	}
	d, err := time.ParseDuration(forRaw)
	if err != nil || d <= 0 {
		fmt.Fprintf(e.stderr, "%s: --for must be a positive Go duration such as 1h, got %q\n%s", prog, forRaw, usage)
		return ExitUsage
	}

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	body := silenceRequest{Resource: resource, Kind: kind, Duration: forRaw, Reason: reason}
	var raw json.RawMessage
	if err := c.Do(context.Background(), http.MethodPost, silencePath, nil, body, &raw); err != nil {
		return e.clientError(err)
	}
	if cf.format == formatJSON {
		if len(strings.TrimSpace(string(raw))) > 0 {
			writeRawJSON(e.stdout, raw)
		}
		return ExitOK
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		fmt.Fprintf(e.stdout, "silence added: %s %s for %s\n", kind, resource, forRaw)
		return ExitOK
	}
	var s client.Silence
	if err := json.Unmarshal(raw, &s); err != nil {
		fmt.Fprintf(e.stderr, "%s: decode silence: %v\n", prog, err)
		return ExitAuth
	}
	line := fmt.Sprintf("silence %d added: %s %s until %s", s.ID, s.Resource.Kind, s.Resource.ID, orDash(s.Until))
	if s.Reason != "" {
		line += " (" + sanitizeCell(s.Reason) + ")"
	}
	fmt.Fprintln(e.stdout, line)
	return ExitOK
}

// runSilenceRemove deletes one silence; delete is idempotent, so a 204 is the
// only success signal.
func runSilenceRemove(e env, prog string, args []string) int {
	usage := fmt.Sprintf("usage: %s silence remove ID [--format text|json]\n", prog)

	fs := flag.NewFlagSet(prog+" silence remove", flag.ContinueOnError)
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
	if len(positional) != 2 || positional[0] != "remove" {
		fmt.Fprintf(e.stderr, "%s: silence remove requires exactly one silence ID\n%s", prog, usage)
		return ExitUsage
	}
	if cf.format != formatText && cf.format != formatJSON {
		fmt.Fprintf(e.stderr, "%s: unknown format %q, expected %s or %s\n%s", prog, cf.format, formatText, formatJSON, usage)
		return ExitUsage
	}
	id, err := parseCommandID("silence", positional[1])
	if err != nil {
		fmt.Fprintf(e.stderr, "%s: %v\n%s", prog, err, usage)
		return ExitUsage
	}

	c, code, ok := e.openDaemon(prog, cf)
	if !ok {
		return code
	}
	if err := c.Do(context.Background(), http.MethodDelete, fmt.Sprintf(silenceIDPath, id), nil, nil, nil); err != nil {
		return e.clientError(err)
	}
	if cf.format == formatJSON {
		renderObjectJSON(e.stdout, struct {
			ID      int64 `json:"id"`
			Removed bool  `json:"removed"`
		}{id, true})
		return ExitOK
	}
	fmt.Fprintf(e.stdout, "silence %d removed\n", id)
	return ExitOK
}

// parseCommandID parses a positive numeric identifier before any request is
// made; a non-numeric ID is a usage error, not an unknown-resource failure.
func parseCommandID(what, raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid %s ID %q", what, raw)
	}
	return id, nil
}

// ---------------------------------------------------------------------------
// renderers
// ---------------------------------------------------------------------------

// renderIncidentList writes the header and one row per incident. Acknowledged
// incidents show their acknowledgement timestamp; the rest show "-".
func renderIncidentList(w io.Writer, list client.IncidentList) {
	fmt.Fprintln(w, statusRow(incidentListFormat,
		"ID", "STATE", "RESOURCE", "OPENED", "DURATION", "ACK", "CLASS", "RESULT_CLASS"))
	for _, inc := range list.Incidents {
		fmt.Fprintln(w, statusRow(incidentListFormat,
			fitCell(strconv.FormatInt(inc.ID, 10), 6),
			fitCell(incidentState(inc), 10),
			fitCell(inc.Resource.ID, 18),
			fitCell(orDash(inc.OpenedAt), 22),
			fitCell(humanGapSeconds(inc.DurationSeconds), 12),
			fitCell(timestamp(inc.AcknowledgedAt), 22),
			fitCell(orDash(inc.Class), 20),
			orDash(inc.ResultClass),
		))
	}
}

// renderIncidentDetail writes every field of one incident document.
func renderIncidentDetail(w io.Writer, inc client.Incident) {
	fmt.Fprintln(w, inc.ID)
	resource := inc.Resource.ID
	if inc.Resource.Kind != "" {
		resource += " (" + inc.Resource.Kind + ")"
	}
	fmt.Fprintf(w, "  resource:      %s\n", orDash(resource))
	fmt.Fprintf(w, "  state:         %s\n", incidentState(inc))
	fmt.Fprintf(w, "  opened:        %s\n", orDash(inc.OpenedAt))
	fmt.Fprintf(w, "  resolved:      %s\n", timestamp(inc.ResolvedAt))
	fmt.Fprintf(w, "  acknowledged:  %s\n", timestamp(inc.AcknowledgedAt))
	fmt.Fprintf(w, "  duration:      %s\n", humanGapSeconds(inc.DurationSeconds))
	fmt.Fprintf(w, "  class:         %s\n", orDash(inc.Class))
	fmt.Fprintf(w, "  result class:  %s\n", orDash(inc.ResultClass))
	if inc.Cause != "" {
		fmt.Fprintf(w, "  cause:         %s\n", inc.Cause)
	}
}

// renderSilenceList writes the header and one row per active silence. The
// reason is shown when the operator recorded one.
func renderSilenceList(w io.Writer, list client.SilenceList) {
	fmt.Fprintln(w, statusRow(silenceListFormat,
		"ID", "RESOURCE", "CREATED", "UNTIL", "ACTIVE", "REASON"))
	for _, s := range list.Silences {
		active := "no"
		if s.Active {
			active = "yes"
		}
		fmt.Fprintln(w, statusRow(silenceListFormat,
			fitCell(strconv.FormatInt(s.ID, 10), 6),
			fitCell(s.Resource.ID, 18),
			fitCell(orDash(s.CreatedAt), 22),
			fitCell(orDash(s.Until), 22),
			fitCell(active, 7),
			orDash(sanitizeCell(s.Reason)),
		))
	}
}

// incidentState renders the open flag as the state word cli.md uses.
func incidentState(inc client.Incident) string {
	if inc.Open {
		return "OPEN"
	}
	return "RESOLVED"
}
