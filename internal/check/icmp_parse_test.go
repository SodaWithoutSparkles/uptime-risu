// Unit tests for the ping dialect parsers.
//
// The contract is docs/development/spec.md §5.2: a parser must declare its dialect, must
// not silently mis-parse the other, and an unparsable summary yields
// icmp.unknown_ping_dialect without touching monitor state (§4.3, §5.5).
package check

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func parseFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "icmp", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(data)
}

func TestParseICMPSummaryIPUtils(t *testing.T) {
	s, ok := parseICMPSummary(ICMPDialectIPUtils, parseFixture(t, "iputils.txt"))
	if !ok {
		t.Fatal("parseICMPSummary(iputils) failed")
	}
	if s.min != 10.123 || s.avg != 12.456 || s.max != 15.789 || s.mdev != 1.234 {
		t.Errorf("summary = %+v, want min 10.123 avg 12.456 max 15.789 mdev 1.234", s)
	}
	if !s.hasMdev {
		t.Error("hasMdev = false, want true for iputils")
	}
}

func TestParseICMPSummaryBusyBox(t *testing.T) {
	s, ok := parseICMPSummary(ICMPDialectBusyBox, parseFixture(t, "busybox.txt"))
	if !ok {
		t.Fatal("parseICMPSummary(busybox) failed")
	}
	if s.min != 10.123 || s.avg != 12.456 || s.max != 15.789 {
		t.Errorf("summary = %+v, want min 10.123 avg 12.456 max 15.789", s)
	}
	if s.hasMdev {
		t.Error("hasMdev = true, want false for busybox (it has no mdev)")
	}
}

func TestParseICMPSummaryRejectsOtherDialect(t *testing.T) {
	tests := []struct {
		name    string
		dialect string
		output  string
	}{
		{"iputils line as busybox", ICMPDialectBusyBox, parseFixture(t, "iputils.txt")},
		{"busybox line as iputils", ICMPDialectIPUtils, parseFixture(t, "busybox.txt")},
		{"mdev line as busybox", ICMPDialectBusyBox, "rtt min/avg/max/mdev = 1.000/2.000/3.000/0.500 ms\n"},
		{"three values as iputils", ICMPDialectIPUtils, "round-trip min/avg/max = 1.000/2.000/3.000 ms\n"},
		{"no units", ICMPDialectBusyBox, "round-trip min/avg/max = 1.000/2.000/3.000\n"},
		{"wrong label", ICMPDialectIPUtils, "trip min/avg/max/mdev = 1.000/2.000/3.000/0.500 ms\n"},
		{"garbage", ICMPDialectIPUtils, "not a ping summary\n"},
		{"empty", ICMPDialectBusyBox, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if s, ok := parseICMPSummary(tt.dialect, tt.output); ok {
				t.Errorf("parseICMPSummary(%q) = %+v, want rejection", tt.dialect, s)
			}
		})
	}
}

func TestParseICMPSummaryUnknownDialect(t *testing.T) {
	fixture := parseFixture(t, "iputils.txt")
	for _, dialect := range []string{"", "gnu", "IPUTILS", "busybox "} {
		if s, ok := parseICMPSummary(dialect, fixture); ok {
			t.Errorf("parseICMPSummary(%q) = %+v, want rejection for an unknown dialect", dialect, s)
		}
	}
}

func TestParseICMPSummaryCRLF(t *testing.T) {
	// A summary line copied through a Windows-flavoured stream still parses.
	output := strings.ReplaceAll(parseFixture(t, "busybox.txt"), "\n", "\r\n")
	s, ok := parseICMPSummary(ICMPDialectBusyBox, output)
	if !ok {
		t.Fatal("parseICMPSummary(busybox, CRLF) failed")
	}
	if s.avg != 12.456 {
		t.Errorf("avg = %v, want 12.456", s.avg)
	}
}
