package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// defaultResolvConf is the host's resolver configuration, read at load time for
// the source-binding loopback warning. Options.resolvConfPath overrides it in
// tests.
const defaultResolvConf = "/etc/resolv.conf"

// Load reads, merges, resolves and validates the configuration at path, which
// is either a file or a directory of *.yaml/*.yml files (§2.3, §4.2).
//
// It returns the resolved *Config and the Diagnostics. Config is nil exactly
// when there is at least one SeverityError diagnostic: a structural failure
// rejects the configuration and the caller keeps the last-known-good one
// (§4.2, §4.3). Environmental findings are warnings and do not stop the
// configuration from applying.
//
// Strict is not consulted here — see Options.
func Load(path string, opts Options) (*Config, Diagnostics) {
	// opts.Strict is not consulted here: --strict is the CLI's exit-code policy
	// (cli.md), not loader behaviour. Only the injectable lookup is read.
	l := &loader{nodeFiles: map[*yaml.Node]string{}, lookPath: exec.LookPath, resolvConf: defaultResolvConf}
	if opts.lookPath != nil {
		l.lookPath = opts.lookPath
	}
	if opts.resolvConfPath != "" {
		l.resolvConf = opts.resolvConfPath
	}

	files, err := configFiles(path)
	if err != nil {
		l.report(SeverityError, ErrNotFound, "", "", "", 0, "%v", err)
		return nil, l.finish()
	}
	l.files = files

	var merged rawTop
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			l.report(SeverityError, ErrNotFound, "", "", file, 0, "read configuration file: %v", err)
			continue
		}
		top := l.decodeFile(file, data)
		mergeRaw(l, &merged, &top)
	}
	l.raw = merged

	cfg := l.resolve()
	if l.diags.HasErrors() {
		// A structural error rejects the whole configuration: there is no
		// partially applied configuration (§4.2 "A reload must never partially
		// apply"). The counts stay filled for the JSON output.
		return nil, l.finish()
	}
	// The warnings are resolved (suppression already applied) and are part of
	// the generation that applies: retain a copy so a caller mutating the
	// returned Diagnostics cannot change the configuration (§4.3).
	cfg.Warnings = append([]Diagnostic(nil), l.diags.Warnings...)
	return cfg, l.finish()
}

// loader carries the state of one Load: the merged raw tree, the files it came
// from, the node→file index used for diagnostics, and the diagnostics so far.
type loader struct {
	files     []string
	raw       rawTop
	diags     Diagnostics
	nodeFiles map[*yaml.Node]string

	// resolvConf is the resolver configuration the source-binding warning
	// reads: defaultResolvConf in production, a fixture when a test injects
	// Options.resolvConfPath.
	resolvConf string

	// lookPath locates an executable in PATH. It defaults to exec.LookPath and
	// exists so tests can make the environmental dependency warnings
	// deterministic (see Options.lookPath).
	lookPath func(string) (string, error)

	// defaults is the resolved global `defaults:` block, applied to monitors
	// that do not set their own values (§4.5, §5.4.2).
	defaults Defaults

	// globalSource is the resolved `risu.networking.outbound_source_address`,
	// in canonical spelling. It is set by resolveRisu before the monitors
	// resolve, because each monitor's effective SourceAddress inherits it.
	globalSource string

	// globalSourceRef is where the global source address was written. A
	// monitor that inherits it reports a problem with the inherited value there
	// rather than at a key the operator never wrote.
	globalSourceRef fieldRef

	// sourceBindingRef is where the first effective outbound source address was
	// written: the global key, or the first monitor's own source_address when
	// the global default is unset. sourceBindingNonLoopback records that at
	// least one effective source is not a loopback address: that is the only
	// combination a loopback stub resolver cannot serve.
	sourceBindingRef         fieldRef
	sourceBindingSet         bool
	sourceBindingNonLoopback bool

	// globalSourceZoneReported records that the inherited global source's IPv6
	// zone was already refused for a dns monitor, so several dns monitors do
	// not repeat the same diagnostic at the same path.
	globalSourceZoneReported bool

	// groupSrc holds each group's source node, index-aligned with
	// l.raw.Groups, so cycle diagnostics can name a file and a line.
	groupSrc []*yaml.Node

	// defaultMaxAgeSet records that `defaults.max_age` was configured. When it
	// was not, each monitor derives max(3 × interval, 60s) from *its own*
	// effective interval rather than inheriting the global default's derivation
	// (§5.4.4).
	defaultMaxAgeSet bool

	// defaultIntervalSet records that a valid `defaults.interval` was
	// configured. A push monitor without its own interval does not warn when
	// the global default supplies one: that is a deliberate operator setting,
	// not an omitted cadence (§5.2).
	defaultIntervalSet bool

	// defaultsOrderInvalid records that `defaults.timeout` exceeds
	// `defaults.interval` and the error was already reported at defaults.*.
	// A monitor that overrides neither key inherits exactly that ordering, so
	// repeating the error at monitors[i].timeout would name a value the
	// operator never wrote.
	defaultsOrderInvalid bool
}

// configFiles resolves the load path into an ordered file list. A directory's
// *.yaml and *.yml files are used in filename order (§2.3); a directory with no
// configuration file is an error, not an empty configuration.
func configFiles(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{path}, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".yaml", ".yml":
			files = append(files, filepath.Join(path, entry.Name()))
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("configuration directory %s contains no *.yaml or *.yml files", path)
	}
	sort.Strings(files)
	return files, nil
}

// decodeFile decodes one file strictly (unknown keys are errors, §4.2 step 2)
// and attributes every diagnostic to that file, which is only possible because
// each file is decoded on its own — after merging, an index no longer knows
// which file it came from.
func (l *loader) decodeFile(file string, data []byte) rawTop {
	// A parallel node tree, used for file/line lookup and for pairing decoded
	// sequence items with their source nodes.
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err == nil {
		l.indexNodes(&root, file)
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var top rawTop
	err := dec.Decode(&top)
	switch {
	case err == nil:
		// A configuration file is exactly one YAML document. Decoding only the
		// first would silently discard the rest, so a second document is a
		// structural error (§4.2 step 2). Multi-file merging happens at the
		// directory level (§2.3); a multi-document file is out of contract.
		if line := nextDocumentLine(dec); line > 0 {
			l.report(SeverityError, ErrMultipleDocuments, "", "", file, line,
				"the file contains more than one YAML document; a configuration file is a single document, and merging is a directory-level operation (§2.3, §4.2). Split the extra documents into separate files")
		}
	case errors.Is(err, io.EOF):
		// An empty file (or one holding only comments) contributes nothing.
		return rawTop{}
	default:
		var typeErr *yaml.TypeError
		if errors.As(err, &typeErr) {
			for _, msg := range typeErr.Errors {
				line, text := splitYAMLError(msg)
				// The decoder's text quotes the offending key or scalar, and
				// either can carry a credential. Report a fixed reason and keep
				// the identifier, the file and the line that localise it.
				// No path for either error. A decoder line can name a raw
				// mapping key (a type error) or point at an anchor definition
				// whose ancestors are user-chosen keys (an unknown field), and
				// either can carry a credential. The fixed reason, the file and
				// the decoder's line still locate the problem.
				if strings.Contains(text, "not found in type") {
					l.report(SeverityError, ErrUnknownField, "", "", file, line,
						"unknown field")
					continue
				}
				l.report(SeverityError, ErrInvalidValue, "", "", file, line,
					"field has the wrong type")
			}
			// Type errors leave other decoded fields available for validation.
			// Keep their locations so an overlay can name the fields it set.
		} else {
			// A fatal error can leave a cyclic alias in the parallel node tree.
			// Report the decoder's location and skip source attribution.
			line, _ := splitYAMLError(err.Error())
			l.report(SeverityError, ErrInvalidValue, "", "", file, line,
				"invalid YAML: the document could not be parsed")
			return top
		}
	}

	l.attachSources(&top, docRoot(&root), file)
	return top
}

// nextDocumentLine reports the line of a file's second YAML document, or 0 when
// the stream is exhausted after the first. It is only called after the first
// document decoded cleanly: a malformed first document is already reported as
// its own syntax error, and probing a half-consumed stream would misattribute
// it to a second document.
func nextDocumentLine(dec *yaml.Decoder) int {
	var doc yaml.Node
	err := dec.Decode(&doc)
	switch {
	case err == nil:
		return nodeLine(&doc)
	case errors.Is(err, io.EOF):
		return 0
	default:
		if line, _ := splitYAMLError(err.Error()); line > 0 {
			return line
		}
		return 1
	}
}

// indexNodes records which file each node came from, so a diagnostic built from
// a node can name its source.
func (l *loader) indexNodes(n *yaml.Node, file string) {
	if n == nil {
		return
	}
	l.nodeFiles[n] = file
	for _, child := range n.Content {
		l.indexNodes(child, file)
	}
}

// noteSource records the file of a value node that a merge installed. A
// yaml.Node is a struct value, so the merged field is a copy and not the node
// the document tree holds: without this the lookup in nodeFiles misses and the
// diagnostic falls back to the file that introduced the block, which is the
// wrong file when a later one overrode the key (§2.3).
func (l *loader) noteSource(n *yaml.Node, file string) {
	if n == nil || file == "" {
		return
	}
	l.nodeFiles[n] = file
}

// attachSources pairs each decoded monitor and group with its YAML node, so a
// diagnostic can carry a file and a line (cli.md: each diagnostic carries a
// file location where one is known).
func (l *loader) attachSources(top *rawTop, root *yaml.Node, file string) {
	if top.Risu != nil {
		top.Risu.src = mapValue(root, "risu")
		top.Risu.file = file
		top.Risu.keySrc = keyNodes(top.Risu.src)
		if top.Risu.Networking != nil {
			top.Risu.Networking.src = mapValue(top.Risu.src, "networking")
			top.Risu.Networking.file = file
		}
	}
	if top.Warnings != nil {
		top.Warnings.src = mapValue(root, "warnings")
	}
	if top.Defaults != nil {
		top.Defaults.src = mapValue(root, "defaults")
		top.Defaults.file = file
	}
	if top.Notifications != nil {
		notif := mapValue(root, "notifications")
		top.Notifications.src = notif
		top.Notifications.file = file
		if top.Notifications.Incidents != nil {
			top.Notifications.Incidents.src = mapValue(notif, "incidents")
		}
		dests := mapValue(notif, "destinations")
		for i, d := range top.Notifications.Destinations {
			if d == nil {
				continue
			}
			d.file = file
			d.src = seqItem(dests, i)
		}
	}
	if top.Access != nil {
		access := mapValue(root, "access")
		top.Access.src = access
		top.Access.file = file
		tokens := mapValue(access, "tokens")
		for i, tok := range top.Access.Tokens {
			if tok == nil {
				continue
			}
			tok.src = seqItem(tokens, i)
			grants := mapValue(tok.src, "grants")
			for j, grant := range tok.Grants {
				if grant == nil {
					continue
				}
				grant.src = seqItem(grants, j)
			}
		}
	}
	if top.Retention != nil {
		top.Retention.src = mapValue(root, "retention")
		top.Retention.file = file
	}
	monitors := mapValue(root, "monitors")
	for i, m := range top.Monitors {
		if m == nil {
			continue
		}
		m.file = file
		m.src = seqItem(monitors, i)
		if m.Push != nil {
			m.Push.src = mapValue(m.src, "push")
		}
	}
	groups := mapValue(root, "groups")
	for i, g := range top.Groups {
		if g == nil {
			continue
		}
		g.file = file
		g.src = seqItem(groups, i)
	}
}

// finish records the configured resource counts and returns the diagnostics.
// The counts are read from the merged tree, not from the resolved Config,
// because an invalid configuration still declares monitors and groups and the
// JSON output reports both (§19.2, cli.md).
//
// A file that failed to decode contributes nothing to the tree, so its entries
// are not counted: the count reports what could be read, which is the honest
// answer when the syntax itself is broken.
func (l *loader) finish() Diagnostics {
	l.diags.Counts = Counts{
		Monitors: len(l.raw.Monitors),
		Groups:   len(l.raw.Groups),
		Routes:   l.routeCount(),
	}
	return l.diags
}

// routeCount is the declared notification-destination count. It is read from
// the merged tree for the same reason the resource counts are: an invalid
// configuration still declares destinations, and cli.md's "routes" count reports
// what the configuration says (§19.2).
func (l *loader) routeCount() int {
	if l.raw.Notifications == nil {
		return 0
	}
	return len(l.raw.Notifications.Destinations)
}

func (l *loader) report(sev Severity, id, path, resource, file string, line int, format string, args ...any) {
	d := Diagnostic{
		ID:       id,
		Severity: sev,
		Resource: resource,
		Path:     path,
		Message:  fmt.Sprintf(format, args...),
		File:     file,
		Line:     line,
	}
	if sev == SeverityError {
		l.diags.Errors = append(l.diags.Errors, d)
		return
	}
	l.diags.Warnings = append(l.diags.Warnings, d)
}

// errAt reports a structural error at a configuration location.
func (l *loader) errAt(id string, r fieldRef, format string, args ...any) {
	l.report(SeverityError, id, r.path, r.resource, l.fileOf(r), nodeLine(r.node), format, args...)
}

// fileOf resolves a reference's source file: the node's file when the node came
// from a document tree, otherwise the block's own file (see refIn).
func (l *loader) fileOf(r fieldRef) string {
	if f := l.nodeFiles[r.node]; f != "" {
		return f
	}
	return r.file
}

// warnAt reports an environmental warning at a configuration location. The
// warning is recorded; the configuration still applies (§4.2).
func (l *loader) warnAt(id string, r fieldRef, format string, args ...any) {
	l.report(SeverityWarning, id, r.path, r.resource, l.fileOf(r), nodeLine(r.node), format, args...)
}

// warnNodeAt reports an environmental warning that describes the node as a
// whole rather than a local resource. The local location is kept for CLI
// diagnosis; NodeLevel tells the API projection to omit it.
func (l *loader) warnNodeAt(id string, r fieldRef, format string, args ...any) {
	l.warnAt(id, r, format, args...)
	l.diags.Warnings[len(l.diags.Warnings)-1].NodeLevel = true
}

func nodeLine(n *yaml.Node) int {
	if n == nil {
		return 0
	}
	return n.Line
}

// splitYAMLError extracts the line and the message from a yaml.v3 diagnostic,
// which arrives either as "line 7: field x not found in type config.rawMonitor"
// or as "yaml: line 7: did not find expected key".
func splitYAMLError(msg string) (int, string) {
	msg = strings.TrimPrefix(msg, "yaml: ")
	rest, ok := strings.CutPrefix(msg, "line ")
	if !ok {
		return 0, msg
	}
	i := strings.Index(rest, ": ")
	if i < 0 {
		return 0, msg
	}
	line, err := strconv.Atoi(rest[:i])
	if err != nil {
		return 0, msg
	}
	return line, strings.TrimSpace(rest[i+2:])
}
