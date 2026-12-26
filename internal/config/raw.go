package config

import (
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// The raw* structs mirror the YAML schema of §4.5, §5.1, §5.2 and §6.2 and
// exist only between decoding and resolution. Scalars that need validation or a
// precise diagnostic — durations, thresholds, weights, concurrency — are
// decoded as yaml.Node values so that this package, not the YAML decoder,
// decides what a bad value means: a percentage must produce
// threshold.percentage_unsupported with the right path, not a generic type
// error, and `max_age: 0` must be accepted as "staleness disabled" (§5.4.2).
//
// A yaml.Node field is a struct value, not a pointer: yaml.v3 dereferences
// pointers before it recognises a node destination, so `*yaml.Node` fails with
// "cannot unmarshal !!int into yaml.Node". An absent key leaves Kind == 0,
// which is what present() tests — and that presence test is what the defaults
// cascade needs: an omitted max_age derives from the effective interval, while
// an explicit 0 must survive as 0 (§5.4.4).
type rawTop struct {
	Risu     *rawRisu      `yaml:"risu"`
	Warnings *rawWarnings  `yaml:"warnings"`
	Defaults *rawDefaults  `yaml:"defaults"`
	Monitors []*rawMonitor `yaml:"monitors"`
	Groups   []*rawGroup   `yaml:"groups"`

	// Notifications is the Phase 4 section (§9, §16); it is modelled in
	// notifications.go. Access is the Phase 6 section (§11, §16); it is
	// modelled in access.go. Retention is the Phase 7 section (§8, D-RET); it
	// is modelled in retention.go.
	Notifications *rawNotifications `yaml:"notifications"`
	Access        *rawAccess        `yaml:"access"`
	Retention     *rawRetention     `yaml:"retention"`
}

type rawRisu struct {
	Name              *string        `yaml:"name"`
	Listen            *string        `yaml:"listen"`
	DataDir           *string        `yaml:"data_dir"`
	Concurrency       yaml.Node      `yaml:"concurrency"`
	ScriptConcurrency yaml.Node      `yaml:"script_concurrency"`
	Timezone          *string        `yaml:"timezone"`
	CORSOrigins       []string       `yaml:"cors_origins"`
	PublicURL         *string        `yaml:"public_url"`
	OverdueGrace      yaml.Node      `yaml:"overdue_grace"`
	Networking        *rawNetworking `yaml:"networking"`

	src  *yaml.Node
	file string

	// keySrc holds the document-tree node of every key this file declared in the
	// block, keyed by YAML key. The block merges per key across files, so after
	// the merge `src` names only the file that introduced the block: a string
	// key has no node of its own in the merged tree, and a key an overlay
	// declared has to keep pointing at the overlay. mergeRisu merges this map
	// last-file-wins, exactly like the values themselves.
	keySrc map[string]*yaml.Node
}

// keyRef locates a diagnostic at one key of the block. The key's own document
// node names the file and line that last set it; the block's file is only the
// fallback for a key whose node is unknown (see refIn).
func (r *rawRisu) keyRef(key, path, resource string) fieldRef {
	if n := r.keySrc[key]; n != nil {
		return refIn(n, path, resource, r.file)
	}
	return refIn(r.src, path, resource, r.file)
}

// rawNetworking is the YAML shape of `risu.networking`: the inbound HTTP
// server's two timeouts and the outbound source-address default. The timeouts
// are yaml.Node values so this package, not the decoder, decides what a bad value
// means, and so an absent key keeps its default instead of being validated as
// malformed (§4.5). The source address is a node for the same reason: a bad
// literal is `risu.outbound_source_address_invalid`, not a generic type error.
type rawNetworking struct {
	ReadTimeout           yaml.Node `yaml:"read_timeout"`
	IdleTimeout           yaml.Node `yaml:"idle_timeout"`
	OutboundSourceAddress yaml.Node `yaml:"outbound_source_address"`

	src  *yaml.Node
	file string
}

type rawWarnings struct {
	Suppressed []string `yaml:"suppressed"`

	src *yaml.Node
}

// suppressedNode returns the node of the entry equal to id, so a diagnostic
// about a bad suppression names the entry rather than the whole list.
func (w *rawWarnings) suppressedNode(id string) *yaml.Node {
	seq := mapValue(w.src, "suppressed")
	if seq == nil || seq.Kind != yaml.SequenceNode {
		return w.src
	}
	for _, item := range seq.Content {
		if item.Value == id {
			return item
		}
	}
	return seq
}

type rawDefaults struct {
	Interval yaml.Node `yaml:"interval"`
	Timeout  yaml.Node `yaml:"timeout"`
	MaxAge   yaml.Node `yaml:"max_age"`

	src  *yaml.Node
	file string
}

type rawMonitor struct {
	ID        string `yaml:"id"`
	Type      string `yaml:"type"`
	Name      string `yaml:"name"`
	Enabled   *bool  `yaml:"enabled"`
	Published *bool  `yaml:"published"`

	Interval          yaml.Node `yaml:"interval"`
	Timeout           yaml.Node `yaml:"timeout"`
	MaxAge            yaml.Node `yaml:"max_age"`
	FailureThreshold  yaml.Node `yaml:"failure_threshold"`
	RecoveryThreshold yaml.Node `yaml:"recovery_threshold"`
	RichMetadata      yaml.Node `yaml:"rich_metadata"`
	// AllowPrivate opts the monitor out of the outbound private-address
	// policy. It is a plain bool: absent and explicit false are the same
	// decision, and only the monitors that dial a target may set it.
	AllowPrivate bool `yaml:"allow_private"`
	// SourceAddress overrides the global outbound source address. It is a plain
	// string: an IP literal with an optional IPv6 %zone. Empty (or absent) means
	// "inherit the global default". Only the monitors that dial a target may set
	// it.
	SourceAddress string `yaml:"source_address"`

	// HTTP.
	Method       string            `yaml:"method"`
	URL          string            `yaml:"url"`
	Headers      map[string]string `yaml:"headers"`
	Body         string            `yaml:"body"`
	ExpectStatus yaml.Node         `yaml:"expect_status"`
	ExpectBody   string            `yaml:"expect_body"`
	// ExpectBodyRegex is a plain string: it is compiled during resolution so a
	// malformed pattern is rejected with this package's path and identifier.
	ExpectBodyRegex string `yaml:"expect_body_regex"`
	// FollowRedirects is a pointer because it defaults to true: absent and an
	// explicit false must stay distinguishable (§5.2).
	FollowRedirects *bool     `yaml:"follow_redirects"`
	MaxRedirects    yaml.Node `yaml:"max_redirects"`

	// TCP, ICMP, DNS and TLS share `target`; `port` and `socket` are TCP's
	// address pair (TLS reuses `port`), `count` and `icmp_dialect` are
	// ICMP-only, `record_type`, `server`, `expect_rcode`, `expect_answers` and
	// `min_answers` are DNS-only, and `server_name` and `min_days` are
	// TLS-only. A key that does not apply to the declared type is not rejected:
	// the spec does not forbid it, and a monitor whose type is mistyped would
	// then produce two errors instead of one.
	Target      string    `yaml:"target"`
	Port        yaml.Node `yaml:"port"`
	Socket      string    `yaml:"socket"`
	Count       yaml.Node `yaml:"count"`
	ICMPDialect string    `yaml:"icmp_dialect"`

	// DNS.
	RecordType    string    `yaml:"record_type"`
	Server        string    `yaml:"server"`
	ExpectRCode   string    `yaml:"expect_rcode"`
	ExpectAnswers []string  `yaml:"expect_answers"`
	MinAnswers    yaml.Node `yaml:"min_answers"`

	// TLS. `target` and `port` are shared with the other types.
	ServerName string    `yaml:"server_name"`
	MinDays    yaml.Node `yaml:"min_days"`

	// Script.
	Command string   `yaml:"command"`
	Args    []string `yaml:"args"`

	// Push.
	Push *rawPush `yaml:"push"`

	// src is the mapping node this monitor was decoded from; file is where it
	// came from. Both exist for diagnostics: paths are indices, and an index
	// does not know which of a directory's files it came from (§2.3, cli.md
	// "where known").
	src  *yaml.Node
	file string
}

// rawPush is the YAML shape of a push monitor's `push:` block (§5.2).
//
// The three token sources are pointers for the same reason rawToken's are:
// "absent" must stay distinct from "present but empty", so an explicitly empty
// `token: ""` is a malformed credential rather than a missing one.
type rawPush struct {
	Token     *string  `yaml:"token"`
	TokenFile *string  `yaml:"token_file"`
	TokenEnv  *string  `yaml:"token_env"`
	Extract   []string `yaml:"extract"`

	src *yaml.Node
}

type rawGroup struct {
	ID      string `yaml:"id"`
	Policy  string `yaml:"policy"`
	Enabled *bool  `yaml:"enabled"`
	// Published defaults to false: a group is not part of the anonymous public
	// status view until an operator says so (§12.1). The pointer keeps an
	// omitted key distinct from an explicit false.
	Published *bool `yaml:"published"`
	// RollUp defaults to true: a DOWN parent group opens one incident covering
	// its children (§9.3, D28).
	RollUp  *bool    `yaml:"roll_up"`
	Members []string `yaml:"members"`

	QuorumThreshold  yaml.Node            `yaml:"quorum_threshold"`
	DegradedFloor    yaml.Node            `yaml:"degraded_floor"`
	TolerateDegraded yaml.Node            `yaml:"tolerate_degraded"`
	Weights          map[string]yaml.Node `yaml:"weights"`

	src  *yaml.Node
	file string
}

// present reports whether a decoded node field was set. An absent key leaves
// the zero Node, whose Kind is 0.
func present(n *yaml.Node) bool { return n != nil && n.Kind != 0 }

// mergeRaw folds one file's decoded tree into the accumulated tree (§2.3):
// sequences append in file order, and a mapping key from a later file overrides
// the same key from an earlier one, per key. There is no cross-file merging of a
// sequence *item*: two files cannot each contribute fields to one monitor,
// because two `monitors:` entries sharing an id are a duplicate id, not a merge.
//
// The merged blocks are mixtures of files, so every override also records the
// file of the value it installed (noteSource), and rawRisu.keySrc records the
// node of each string key: a diagnostic about the effective value must point at
// the file and line that wrote it, not at the file that introduced the block.
func mergeRaw(l *loader, dst *rawTop, src *rawTop) {
	if src.Risu != nil {
		if dst.Risu == nil {
			copied := *src.Risu
			dst.Risu = &copied
		} else {
			mergeRisu(l, dst.Risu, src.Risu)
		}
	}
	if src.Warnings != nil {
		if dst.Warnings == nil {
			copied := *src.Warnings
			dst.Warnings = &copied
		} else {
			// suppressed is a sequence: append (§2.3).
			dst.Warnings.Suppressed = append(dst.Warnings.Suppressed, src.Warnings.Suppressed...)
		}
	}
	if src.Defaults != nil {
		if dst.Defaults == nil {
			copied := *src.Defaults
			dst.Defaults = &copied
		} else {
			mergeDefaults(l, dst.Defaults, src.Defaults)
		}
	}
	dst.Monitors = append(dst.Monitors, src.Monitors...)
	dst.Groups = append(dst.Groups, src.Groups...)
	if src.Notifications != nil {
		if dst.Notifications == nil {
			copied := *src.Notifications
			copied.Destinations = append([]*rawDestination(nil), src.Notifications.Destinations...)
			dst.Notifications = &copied
		} else {
			mergeNotifications(l, dst.Notifications, src.Notifications)
		}
	}
	if src.Access != nil {
		if dst.Access == nil {
			copied := *src.Access
			copied.Tokens = append([]*rawToken(nil), src.Access.Tokens...)
			dst.Access = &copied
		} else {
			mergeAccess(l, dst.Access, src.Access)
		}
	}
	if src.Retention != nil {
		if dst.Retention == nil {
			copied := *src.Retention
			dst.Retention = &copied
		} else {
			mergeRetention(l, dst.Retention, src.Retention)
		}
	}
}

// mergeNotifications applies §2.3 to `notifications:`: destinations append in
// file order, while a scalar key from a later file overrides the earlier one.
// The incidents mapping is merged per key for the same reason.
func mergeNotifications(l *loader, dst, src *rawNotifications) {
	if present(&src.CoalesceWindow) {
		dst.CoalesceWindow = src.CoalesceWindow
		l.noteSource(&dst.CoalesceWindow, src.file)
	}
	if present(&src.RateLimit) {
		dst.RateLimit = src.RateLimit
		l.noteSource(&dst.RateLimit, src.file)
	}
	if present(&src.RateLimitWindow) {
		dst.RateLimitWindow = src.RateLimitWindow
		l.noteSource(&dst.RateLimitWindow, src.file)
	}
	if present(&src.MaxAttempts) {
		dst.MaxAttempts = src.MaxAttempts
		l.noteSource(&dst.MaxAttempts, src.file)
	}
	if present(&src.RetryDelay) {
		dst.RetryDelay = src.RetryDelay
		l.noteSource(&dst.RetryDelay, src.file)
	}
	if src.Incidents != nil {
		if dst.Incidents == nil {
			copied := *src.Incidents
			dst.Incidents = &copied
		} else {
			if src.Incidents.Monitors != nil {
				dst.Incidents.Monitors = src.Incidents.Monitors
			}
			if src.Incidents.Groups != nil {
				dst.Incidents.Groups = src.Incidents.Groups
			}
			if src.Incidents.Degraded != nil {
				dst.Incidents.Degraded = src.Incidents.Degraded
			}
			if src.Incidents.Unknown != nil {
				dst.Incidents.Unknown = src.Incidents.Unknown
			}
			dst.Incidents.src = src.Incidents.src
		}
	}
	dst.Destinations = append(dst.Destinations, src.Destinations...)
}

// mergeRisu and mergeDefaults apply "later file overrides scalar, per key"
// (§2.3). Only keys the later file actually declares are overridden; a key it
// omits keeps the earlier file's value.
//
// The per-key source follows the effective value, not the key's mere presence:
// keySrc moves to the later file only for a key whose value the later file
// actually installed. An explicit null leaves the earlier value in effect for a
// pointer or slice key, so it must not claim the earlier value's diagnostics.
func mergeRisu(l *loader, dst, src *rawRisu) {
	if dst.keySrc == nil {
		dst.keySrc = make(map[string]*yaml.Node, len(src.keySrc))
	}
	// moveKey records that the later file supplied the key's effective value,
	// so a diagnostic about it names the later file and line. A key the later
	// file omits keeps the source it already had.
	moveKey := func(key string, overridden bool) {
		if !overridden {
			return
		}
		if n := src.keySrc[key]; n != nil {
			dst.keySrc[key] = n
		}
	}
	moveKey("name", src.Name != nil)
	moveKey("listen", src.Listen != nil)
	moveKey("data_dir", src.DataDir != nil)
	moveKey("timezone", src.Timezone != nil)
	moveKey("public_url", src.PublicURL != nil)
	moveKey("concurrency", present(&src.Concurrency))
	moveKey("script_concurrency", present(&src.ScriptConcurrency))
	moveKey("overdue_grace", present(&src.OverdueGrace))
	if src.CORSOrigins != nil {
		moveKey("cors_origins", true)
		dst.CORSOrigins = src.CORSOrigins
	}

	overrideString(&dst.Name, src.Name)
	overrideString(&dst.Listen, src.Listen)
	overrideString(&dst.DataDir, src.DataDir)
	overrideString(&dst.Timezone, src.Timezone)
	overrideString(&dst.PublicURL, src.PublicURL)
	if present(&src.Concurrency) {
		dst.Concurrency = src.Concurrency
		l.noteSource(&dst.Concurrency, src.file)
	}
	if present(&src.ScriptConcurrency) {
		dst.ScriptConcurrency = src.ScriptConcurrency
		l.noteSource(&dst.ScriptConcurrency, src.file)
	}
	if present(&src.OverdueGrace) {
		dst.OverdueGrace = src.OverdueGrace
		l.noteSource(&dst.OverdueGrace, src.file)
	}
	// `networking:` merges per key like the rest of `risu:`: a later file that
	// declares only one timeout leaves the other at the earlier file's value.
	// The block's src is only a fallback location for an absent key, so it keeps
	// pointing at the file that introduced the block.
	if src.Networking != nil {
		if dst.Networking == nil {
			copied := *src.Networking
			dst.Networking = &copied
		}
		mergeNetworking(l, dst.Networking, src.Networking)
	}
}

// mergeNetworking applies §2.3 to `risu.networking:`. Each overridden value
// node is re-registered with its own file: the yaml.Node is copied by value, so
// the merged field is not the node in the later file's document tree.
func mergeNetworking(l *loader, dst, src *rawNetworking) {
	if present(&src.ReadTimeout) {
		dst.ReadTimeout = src.ReadTimeout
		l.noteSource(&dst.ReadTimeout, src.file)
	}
	if present(&src.IdleTimeout) {
		dst.IdleTimeout = src.IdleTimeout
		l.noteSource(&dst.IdleTimeout, src.file)
	}
	if present(&src.OutboundSourceAddress) {
		dst.OutboundSourceAddress = src.OutboundSourceAddress
		l.noteSource(&dst.OutboundSourceAddress, src.file)
	}
}

func mergeDefaults(l *loader, dst, src *rawDefaults) {
	if present(&src.Interval) {
		dst.Interval = src.Interval
		l.noteSource(&dst.Interval, src.file)
	}
	if present(&src.Timeout) {
		dst.Timeout = src.Timeout
		l.noteSource(&dst.Timeout, src.file)
	}
	if present(&src.MaxAge) {
		dst.MaxAge = src.MaxAge
		l.noteSource(&dst.MaxAge, src.file)
	}
}

func overrideString(dst **string, src *string) {
	if src != nil {
		*dst = src
	}
}

// fieldRef identifies the configuration location a diagnostic is about.
type fieldRef struct {
	// path is the configuration path, e.g. groups[2].members (cli.md).
	path string
	// resource is the monitor or group id, when the location is inside one.
	resource string
	// node is the source node, when there is one; the loader resolves the file
	// and line from it.
	node *yaml.Node
	// file is the fallback source file for a node that came out of a merged
	// file rather than being looked up in the document tree (see refIn).
	file string
}

// ref builds a fieldRef from an item's document node, looking up one of its
// keys so that the diagnostic points at the field rather than at the whole
// item.
func ref(src *yaml.Node, path, resource, key string) fieldRef {
	n := mapValue(src, key)
	if n == nil {
		// The key is absent from the document tree (a fallback, an inherited
		// value): point at the item so the file and line still name something.
		n = src
	}
	return fieldRef{path: path, resource: resource, node: n}
}

// refIn builds a fieldRef whose location is a decoded value node, with the file
// taken from the block it belongs to. It is used for the `risu:` and
// `defaults:` blocks, which a later file can override field by field: after
// merging, only the value node still knows the line it came from.
func refIn(n *yaml.Node, path, resource, file string) fieldRef {
	return fieldRef{path: path, resource: resource, node: n, file: file}
}

// itemRef points a diagnostic at a whole item, e.g. a warning about a monitor.
func itemRef(src *yaml.Node, path, resource string) fieldRef {
	return fieldRef{path: path, resource: resource, node: src}
}

// docRoot unwraps a document node. yaml.v3 hands back a DocumentNode when a
// whole file is decoded into a yaml.Node.
func docRoot(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		return n.Content[0]
	}
	return n
}

// mapValue returns the value node of key in a mapping node, or nil. A nil or
// non-mapping node has no keys, so callers never need to check the shape first.
func mapValue(n *yaml.Node, key string) *yaml.Node {
	n = docRoot(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// keyNodes returns every key's value node of a mapping, keyed by the YAML key.
// A block that merges per key across files uses it to keep each key's own
// document node, so a diagnostic about a key an overlay declared names the
// overlay rather than the file that introduced the block (§2.3).
//
// YAML merge keys (`<<: *anchor`, `<<: {…}` and `<<: [*a, *b]`) are expanded
// with the language's precedence: keys the mapping declares itself win, and in a
// merge sequence the earlier mapping wins. A key installed by a merge therefore
// points at the anchor's value node — the location that actually wrote the
// value — instead of falling back to the value it replaced.
func keyNodes(n *yaml.Node) map[string]*yaml.Node {
	n = docRoot(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	m := make(map[string]*yaml.Node, len(n.Content)/2)
	addKeyNodes(m, n, true, make(map[*yaml.Node]bool))
	return m
}

// addKeyNodes indexes a mapping's keys and the keys its merge entries install.
// force makes a key overwrite an existing entry: it is set for the mapping's own
// keys and cleared for merged ones, so an explicit key beats a merge and an
// earlier merge source beats a later one.
//
// seen holds the alias and mapping nodes on the current recursion path: a node
// already on the path is a cycle and is skipped. Cycle detection is the only
// bound, so a deep but valid merge chain is walked to its end; the walk is then
// bounded by the finite acyclic node graph, which the YAML decoder has already
// recursed over to parse the document.
func addKeyNodes(m map[string]*yaml.Node, n *yaml.Node, force bool, seen map[*yaml.Node]bool) {
	n = docRoot(n)
	if n == nil {
		return
	}
	if n.Kind == yaml.AliasNode || n.Kind == yaml.MappingNode {
		if seen[n] {
			return
		}
		seen[n] = true
		defer delete(seen, n)
	}
	switch n.Kind {
	case yaml.MappingNode:
		// The mapping's own keys are indexed first: under YAML's merge rule they
		// take precedence over every `<<` entry, whatever order they appear in.
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, value := n.Content[i], n.Content[i+1]
			if isMergeKey(key) {
				continue
			}
			if _, exists := m[key.Value]; exists && !force {
				continue
			}
			m[key.Value] = value
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			if isMergeKey(n.Content[i]) {
				addKeyNodes(m, n.Content[i+1], false, seen)
			}
		}
	case yaml.AliasNode:
		addKeyNodes(m, n.Alias, force, seen)
	case yaml.SequenceNode:
		for _, item := range n.Content {
			addKeyNodes(m, item, force, seen)
		}
	}
}

// isMergeKey reports whether a key node is YAML's merge indicator. A quoted
// "<<" is a plain string key and not a merge (the decoder rejects it as an
// unknown field), so the resolved tag decides.
func isMergeKey(n *yaml.Node) bool {
	return n != nil && n.Value == "<<" && n.ShortTag() == "!!merge"
}

// seqItem returns item i of a sequence node, or nil when the node is not a
// sequence or is shorter. It pairs a decoded item with the node it came from.
func seqItem(n *yaml.Node, i int) *yaml.Node {
	n = docRoot(n)
	if n == nil || n.Kind != yaml.SequenceNode || i < 0 || i >= len(n.Content) {
		return nil
	}
	return n.Content[i]
}

// scalarText returns the text of a scalar node. ok is false for a missing node
// and for a mapping or sequence, both of which mean "this is not a scalar value
// and cannot be read as one".
func scalarText(n *yaml.Node) (string, bool) {
	if n == nil || n.Kind != yaml.ScalarNode {
		return "", false
	}
	return n.Value, true
}

// hasPercent reports the §6.2 percentage case: `k: 50%`. It is checked before
// parsing so that the diagnostic names the rule that was broken rather than
// reporting a generic parse failure.
func hasPercent(s string) bool { return strings.Contains(s, "%") }

// atoi parses a trimmed decimal integer scalar.
func atoi(s string) (int, bool) {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, false
	}
	return v, true
}
