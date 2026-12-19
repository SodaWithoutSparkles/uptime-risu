package config

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"sort"
	"time"
)

// Fingerprint returns the semantic identity of the resolved configuration: a
// stable SHA-256 digest of the parts that describe what the engine evaluates and
// records. It is what an applied reload compares to decide whether a change can
// alter evaluation or history (§6.6, D-REL): only such a change bumps
// config_generation.
//
// Presentation-only fields are deliberately absent: a monitor's display name
// (§10.2) and the published flags (§12.1) change what is displayed, never a
// check, a verdict or a transition. They are covered by
// PresentationFingerprint instead, so a cosmetic reload still applies without
// moving the generation. Reconfigure treats a reload as a no-op only when both
// digests match.
//
// The digest is built by hand rather than by marshalling a Config because the
// resolved struct carries derivation-only and provenance fields (Index, File,
// Line) whose values move when an equivalent configuration is split across
// files differently. Every field is written length-prefixed or fixed-width, so
// no value can be confused with a delimiter.
//
// Included:
//
//   - the resolved defaults (interval, timeout, max_age);
//   - every monitor, sorted by id: id, type, enabled, interval, timeout,
//     max_age, failure/recovery thresholds, rich_metadata, and every field of
//     the type block its Type selects. Rich metadata is included because it
//     changes the result metadata recorded in history (§5.5), even though it
//     never changes health.
//   - every group, sorted by id: id (a group's presented name is its id; the
//     configuration declares no separate display name, §4.5), policy, enabled,
//     members (id, kind, weight, enabled, in their declared order),
//     quorum_threshold, degraded_floor with its set/unset distinction,
//     tolerate_degraded with its set/unset distinction, and roll_up.
//
// Monitor and group order, Index, File and Line are excluded because they are
// provenance and diagnostic position, not content: two configurations that
// differ only in the order their resources appear (for example a directory
// merge) are the same configuration. Header map iteration is sorted, and
// expect_status ranges are sorted because they describe a set of accepted
// statuses.
//
// Excluded: Access, Notifications, Retention, SuppressedWarnings and Risu. They
// change who may read the status, where alerts go, how long history is kept,
// which warnings are suppressed and how the probe presents itself — none of
// them changes a check's outcome, a group's verdict, or a transition. The probe
// name is presentation only and is covered by PresentationFingerprint. A reload
// that changes only those still applies (the caller swaps each subsystem), but
// it does not bump config_generation.
//
// A nil *Config fingerprints as the empty digest input; callers never pass nil
// because Load returns nil only for a rejected configuration.
func (c *Config) Fingerprint() string {
	return c.fingerprint(false)
}

// PresentationFingerprint returns the digest of everything that makes a
// configuration observably different without changing evaluation: every
// semantic field Fingerprint covers, plus the presentation-only fields a
// snapshot, the public view or a notification payload exposes — the probe name
// (risu.name, used by notification templates), each monitor's Name (§10.2),
// each monitor's Published (§12.1) and each group's Published (§12.1). A group
// has no separate display name — its presented name is its id, which is already
// semantic because history and membership key on it.
//
// An applied reload compares this digest too: when only it changed, the new
// configuration is applied so the snapshot, public view or next payload shows
// the new name or published state, but config_generation stays where it is and
// the stored semantic fingerprint is not rewritten. Like Fingerprint it
// excludes Access, Notifications, Retention, warnings and the rest of the Risu
// block, which each have their own swap path.
func (c *Config) PresentationFingerprint() string {
	return c.fingerprint(true)
}

// fingerprint builds either digest. presentation adds the presentation-only
// fields; the semantic digest is a strict subset of the presentation one.
func (c *Config) fingerprint(presentation bool) string {
	h := sha256.New()
	w := &fpWriter{h: h}
	if presentation {
		w.str("risu.config.presentation-fingerprint.v1")
	} else {
		w.str("risu.config.fingerprint.v1")
	}
	if c == nil {
		return hex.EncodeToString(h.Sum(nil))
	}

	w.duration(c.Defaults.Interval)
	w.duration(c.Defaults.Timeout)
	w.duration(c.Defaults.MaxAge)
	if presentation {
		// The probe name is rendered into every notification payload and the
		// state view, so a rename must apply (though it is not semantic).
		w.str(c.Risu.Name)
	}

	monitors := make([]*Monitor, 0, len(c.Monitors))
	for _, m := range c.Monitors {
		if m != nil {
			monitors = append(monitors, m)
		}
	}
	sort.Slice(monitors, func(i, j int) bool { return monitors[i].ID < monitors[j].ID })
	w.int(int64(len(monitors)))
	for _, m := range monitors {
		fingerprintMonitor(w, m, presentation)
	}

	groups := make([]*Group, 0, len(c.Groups))
	for _, g := range c.Groups {
		if g != nil {
			groups = append(groups, g)
		}
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].ID < groups[j].ID })
	w.int(int64(len(groups)))
	for _, g := range groups {
		fingerprintGroup(w, g, presentation)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// fingerprintMonitor encodes one monitor's evaluation-relevant fields and, when
// presentation is set, the fields that are only displayed. Only the block
// selected by Type is encoded, because the engine ignores every other block even
// if a hand-built Config left one populated.
func fingerprintMonitor(w *fpWriter, m *Monitor, presentation bool) {
	w.str(m.ID)
	if presentation {
		w.str(m.Name)
		w.bool(m.Published)
	}
	w.str(string(m.Type))
	w.bool(m.Enabled)
	w.duration(m.Interval)
	w.duration(m.Timeout)
	w.duration(m.MaxAge)
	w.int(int64(m.FailureThreshold))
	w.int(int64(m.RecoveryThreshold))
	w.str(string(m.RichMetadata))
	// allow_private changes whether a check can reach its target, so a reload
	// that flips only this key must bump the generation and apply. Only the
	// opt-in is encoded: the default (false) writes no extra bytes, so a
	// configuration that predates the key keeps its fingerprint — and
	// therefore its config_generation — across an upgrade (§6.6). The tag keeps
	// true and false from encoding to the same byte stream.
	if m.AllowPrivate {
		w.str("allow_private")
	}
	// The effective outbound source address decides which host address the check
	// leaves from, so a reload that changes it must bump the generation and reset
	// the counters: the same target can become reachable, or a working bind can
	// start failing. Only a non-empty value is encoded, so a configuration that
	// predates the key keeps its fingerprint — and its config_generation — across
	// an upgrade (§6.6). The tag keeps the inherited global value from being
	// confused with a monitor's own spelling.
	if m.SourceAddress != "" {
		w.str("source_address")
		w.str(m.SourceAddress)
	}

	switch m.Type {
	case MonitorTypeHTTP:
		w.str("http")
		if m.HTTP == nil {
			w.bool(false)
			return
		}
		w.bool(true)
		w.str(m.HTTP.URL)
		w.str(m.HTTP.Method)
		keys := make([]string, 0, len(m.HTTP.Headers))
		for k := range m.HTTP.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		w.int(int64(len(keys)))
		for _, k := range keys {
			w.str(k)
			w.str(m.HTTP.Headers[k])
		}
		w.str(m.HTTP.Body)
		ranges := append([]Range(nil), m.HTTP.ExpectStatus...)
		sort.Slice(ranges, func(i, j int) bool {
			if ranges[i].Lo != ranges[j].Lo {
				return ranges[i].Lo < ranges[j].Lo
			}
			return ranges[i].Hi < ranges[j].Hi
		})
		w.int(int64(len(ranges)))
		for _, r := range ranges {
			w.int(int64(r.Lo))
			w.int(int64(r.Hi))
		}
		w.str(m.HTTP.ExpectBody)
		// The compiled pattern participates by its source text: two patterns
		// that differ only in spelling are still different assertions. A nil
		// pattern writes the empty string, which no compiled pattern can be.
		if m.HTTP.ExpectBodyRegex != nil {
			w.str(m.HTTP.ExpectBodyRegex.String())
		} else {
			w.str("")
		}
		// The redirect policy changes which response the assertions see, so a
		// reload that flips it must apply. Both are written unconditionally:
		// the defaults are part of the configuration's meaning.
		w.bool(m.HTTP.FollowRedirects)
		w.int(int64(m.HTTP.MaxRedirects))
	case MonitorTypeTCP:
		w.str("tcp")
		if m.TCP == nil {
			w.bool(false)
			return
		}
		w.bool(true)
		// A socket-mode monitor is tagged and carries the socket path instead
		// of a target; Target and Port are always zero there. The empty case
		// writes no extra bytes, so a configuration that predates unix sockets
		// keeps its fingerprint — and therefore its config_generation — across
		// an upgrade (§6.6). The tag keeps the two modes from encoding to the
		// same byte stream.
		if m.TCP.Socket != "" {
			w.str("unix")
			w.str(m.TCP.Socket)
		}
		w.str(m.TCP.Target)
		w.int(int64(m.TCP.Port))
	case MonitorTypeICMP:
		w.str("icmp")
		if m.ICMP == nil {
			w.bool(false)
			return
		}
		w.bool(true)
		w.str(m.ICMP.Target)
		w.int(int64(m.ICMP.Count))
		w.str(m.ICMP.Dialect)
	case MonitorTypeDNS:
		w.str("dns")
		if m.DNS == nil {
			w.bool(false)
			return
		}
		w.bool(true)
		w.str(m.DNS.Target)
		w.str(m.DNS.RecordType)
		w.str(m.DNS.Server)
		w.str(m.DNS.ExpectRCode)
		w.int(int64(len(m.DNS.ExpectAnswers)))
		for _, answer := range m.DNS.ExpectAnswers {
			w.str(answer)
		}
		w.int(int64(m.DNS.MinAnswers))
	case MonitorTypeTLS:
		w.str("tls")
		if m.TLS == nil {
			w.bool(false)
			return
		}
		w.bool(true)
		w.str(m.TLS.Target)
		w.int(int64(m.TLS.Port))
		w.str(m.TLS.ServerName)
		w.int(int64(m.TLS.MinDays))
	case MonitorTypeScript:
		w.str("script")
		if m.Script == nil {
			w.bool(false)
			return
		}
		w.bool(true)
		w.str(m.Script.Command)
		w.int(int64(len(m.Script.Args)))
		for _, a := range m.Script.Args {
			w.str(a)
		}
	case MonitorTypePush:
		w.str("push")
		if m.Push == nil {
			w.bool(false)
			return
		}
		w.bool(true)
		// The secret is never fingerprinted; the source, which is not a
		// secret, distinguishes a literal from a file or environment
		// credential (§11.1).
		w.str(string(m.Push.Token.Source))
		w.int(int64(len(m.Push.Extract)))
		for _, key := range m.Push.Extract {
			w.str(key)
		}
	}
}

// fingerprintGroup encodes one group's evaluation-relevant fields and, when
// presentation is set, its published flag. Members are encoded in declared
// order: it is the order the snapshot presents and cannot be changed by
// splitting files, because members are declared inline.
func fingerprintGroup(w *fpWriter, g *Group, presentation bool) {
	w.str(g.ID)
	w.str(string(g.Policy))
	w.bool(g.Enabled)
	w.int(int64(len(g.Members)))
	for _, mem := range g.Members {
		w.str(mem.ID)
		w.str(string(mem.Kind))
		w.int(int64(mem.Weight))
		w.bool(mem.Enabled)
	}
	w.int(int64(g.QuorumThreshold))
	w.bool(g.DegradedFloorSet)
	w.int(int64(g.DegradedFloor))
	w.bool(g.TolerateDegraded != nil)
	if g.TolerateDegraded != nil {
		w.int(int64(*g.TolerateDegraded))
	}
	w.bool(g.RollUp)
	if presentation {
		w.bool(g.Published)
	}
}

// fpWriter is the deterministic encoder behind Fingerprint. Strings are written
// as a length followed by their bytes, integers as fixed-width big-endian
// values, so concatenation is unambiguous.
type fpWriter struct {
	h hash.Hash
}

func (w *fpWriter) str(s string) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(len(s)))
	w.h.Write(buf[:])
	w.h.Write([]byte(s))
}

func (w *fpWriter) int(v int64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(v))
	w.h.Write(buf[:])
}

func (w *fpWriter) bool(v bool) {
	if v {
		w.h.Write([]byte{1})
		return
	}
	w.h.Write([]byte{0})
}

func (w *fpWriter) duration(d time.Duration) { w.int(int64(d)) }
