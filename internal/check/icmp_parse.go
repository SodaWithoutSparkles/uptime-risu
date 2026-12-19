package check

import (
	"regexp"
	"strconv"
	"strings"
)

// ping output dialects (§5.2). The checker takes the dialect as a string so it
// stays independent of internal/config; these are the values a resolved monitor
// carries.
const (
	// ICMPDialectIPUtils is iputils `ping`: its summary carries an `mdev`
	// component.
	ICMPDialectIPUtils = "iputils"
	// ICMPDialectBusyBox is busybox `ping`: its summary has no `mdev`
	// component.
	ICMPDialectBusyBox = "busybox"
)

// WarningICMPUnknownPingDialect is the stable §4.3 warning recorded when the
// configured dialect cannot parse the ping output. Extraction failure never
// changes the monitor's state (§5.5).
const WarningICMPUnknownPingDialect = "icmp.unknown_ping_dialect"

// The two summaries are deliberately anchored to a whole line and to the
// summary shape of exactly one dialect. iputils must carry `mdev`; busybox must
// not. A line from the other dialect therefore fails both parsers instead of
// being half-read — reading `mdev` out of a busybox line is worse than
// reporting nothing (§5.2).
var (
	iputilsSummaryRe = regexp.MustCompile(`^\s*rtt\s+min/avg/max/mdev\s*=\s*(` + numberPattern + `)/(` + numberPattern + `)/(` + numberPattern + `)/(` + numberPattern + `)\s*ms\s*$`)
	busyboxSummaryRe = regexp.MustCompile(`^\s*round-trip\s+min/avg/max\s*=\s*(` + numberPattern + `)/(` + numberPattern + `)/(` + numberPattern + `)\s*ms\s*$`)
)

// numberPattern matches a non-negative decimal, with or without a fractional
// part. It is a string so both expressions share one definition.
const numberPattern = `[0-9]+(?:\.[0-9]+)?`

// icmpSummary is one parsed ping summary line, in milliseconds.
type icmpSummary struct {
	min  float64
	avg  float64
	max  float64
	mdev float64
	// hasMdev is true only for the iputils dialect.
	hasMdev bool
}

// parseICMPSummary parses output for exactly the declared dialect. It returns
// false for an unknown dialect and for any output the declared dialect does not
// produce; it never guesses (§5.2, §5.5).
func parseICMPSummary(dialect, output string) (icmpSummary, bool) {
	re, wantMdev, ok := summaryPattern(dialect)
	if !ok {
		return icmpSummary{}, false
	}
	return findSummary(re, output, wantMdev)
}

// summaryPattern selects the parser for a declared dialect.
func summaryPattern(dialect string) (*regexp.Regexp, bool, bool) {
	switch dialect {
	case ICMPDialectIPUtils:
		return iputilsSummaryRe, true, true
	case ICMPDialectBusyBox:
		return busyboxSummaryRe, false, true
	default:
		return nil, false, false
	}
}

// findSummary scans output line by line and parses the first summary line that
// matches the selected dialect.
func findSummary(re *regexp.Regexp, output string, wantMdev bool) (icmpSummary, bool) {
	for _, line := range strings.Split(output, "\n") {
		m := re.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		s, ok := decodeSummary(m, wantMdev)
		if !ok {
			return icmpSummary{}, false
		}
		return s, true
	}
	return icmpSummary{}, false
}

// decodeSummary converts the capture groups. The iputils expression captures
// four numbers, the busybox expression three.
func decodeSummary(m []string, wantMdev bool) (icmpSummary, bool) {
	if len(m) < 4 {
		return icmpSummary{}, false
	}
	vals := make([]float64, 0, len(m)-1)
	for _, raw := range m[1:] {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return icmpSummary{}, false
		}
		vals = append(vals, v)
	}
	if wantMdev {
		if len(vals) != 4 {
			return icmpSummary{}, false
		}
		return icmpSummary{min: vals[0], avg: vals[1], max: vals[2], mdev: vals[3], hasMdev: true}, true
	}
	if len(vals) != 3 {
		return icmpSummary{}, false
	}
	return icmpSummary{min: vals[0], avg: vals[1], max: vals[2]}, true
}
