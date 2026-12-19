// Unit tests for the DNS checker.
//
// Every expectation is a transcription of the Phase 7 DNS monitor contract: the
// dig argument vector, the +yaml parsing rules, the result-class mapping
// (§5.4.3: execution errors are DOWN; result_class is a diagnostic) and the
// bounded rich metadata rule (§5.5). The tests are hermetic: they install fake
// `dig` scripts in a temp directory and never touch the network or a resolver.
package check

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// fakeDig writes an executable /bin/sh script that records its argv (when
// argvPath is non-empty), emits fixture verbatim and exits with code. It is the
// DNS counterpart of fakePing.
func fakeDig(t *testing.T, fixture string, code int, argvPath string) string {
	t.Helper()

	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	if argvPath != "" {
		fmt.Fprintf(&b, "printf '%%s\\n' \"$@\" > %s\n", shellQuote(argvPath))
	}
	if !strings.HasSuffix(fixture, "\n") {
		fixture += "\n"
	}
	b.WriteString("cat <<'RISU_STDOUT'\n")
	b.WriteString(fixture)
	b.WriteString("RISU_STDOUT\n")
	fmt.Fprintf(&b, "exit %d\n", code)

	path := filepath.Join(t.TempDir(), "dig")
	if err := os.WriteFile(path, []byte(b.String()), 0o755); err != nil {
		t.Fatalf("write fake dig: %v", err)
	}
	return path
}

// shellQuote wraps s in single quotes for /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// dnsFixture reads one dig-output fixture.
func dnsFixture(t *testing.T, name string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("testdata", "dns", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(data)
}

// checkDNSClass asserts the class and the OK invariant.
func checkDNSClass(t *testing.T, o Outcome, want model.ResultClass) {
	t.Helper()
	if o.Class != want {
		t.Fatalf("Class = %q, want %q (err %q)", o.Class, want, o.Err)
	}
	if wantOK := want == model.ResultOK; o.OK != wantOK {
		t.Fatalf("OK = %v with class %q, want %v", o.OK, want, wantOK)
	}
}

// readArgv returns the argv a fake dig recorded.
func readArgv(t *testing.T, path string) []string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read recorded argv: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func TestDNS_ARecordSuccessAndArgv(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, argvPath)

	o := DNS(context.Background(), DNSCheck{
		Target:        "example.com",
		RecordType:    "A",
		Server:        "1.1.1.1",
		ExpectRCode:   "NOERROR",
		ExpectAnswers: []string{"93.184.216.34"},
		MinAnswers:    1,
		Timeout:       2 * time.Second,
		DigPath:       dig,
	})
	checkDNSClass(t, o, model.ResultOK)
	if o.Err != "" {
		t.Errorf("Err = %q, want empty on success", o.Err)
	}
	if o.Latency <= 0 {
		t.Errorf("Latency = %s, want the measured wall duration > 0", o.Latency)
	}

	got := readArgv(t, argvPath)
	want := []string{
		"@1.1.1.1",
		"-q",
		"example.com",
		"-t",
		"A",
		"-r",
		"+yaml",
		"+time=2",
		"+tries=1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dig argv = %q, want %q", got, want)
	}
}

// TestDNS_QueryAndTypeAreOptionValues pins the argv contract: the name and the
// type are bound to -q and -t rather than passed positionally, so a target that
// looks like a dig option cannot be read as one. -r keeps ~/.digrc from
// injecting options of its own.
func TestDNS_QueryAndTypeAreOptionValues(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, argvPath)

	o := DNS(context.Background(), DNSCheck{
		Target:     "+trace",
		RecordType: "A",
		Timeout:    time.Second,
		DigPath:    dig,
	})
	checkDNSClass(t, o, model.ResultOK)

	argv := readArgv(t, argvPath)
	wantPrefix := []string{"-q", "+trace", "-t", "A", "-r"}
	if len(argv) < len(wantPrefix) || !reflect.DeepEqual(argv[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("dig argv = %q, want it to start with %q", argv, wantPrefix)
	}
	for i, arg := range argv {
		if arg == "+trace" && (i == 0 || argv[i-1] != "-q") {
			t.Errorf("dig argv = %q: %q at index %d is not the -q value", argv, arg, i)
		}
	}
}

func TestDNS_ServerAtPrefixAccepted(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, argvPath)

	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Server:     "@9.9.9.9",
		Timeout:    time.Second,
		DigPath:    dig,
	})
	checkDNSClass(t, o, model.ResultOK)
	if got := readArgv(t, argvPath)[0]; got != "@9.9.9.9" {
		t.Errorf("argv[0] = %q, want a single @ prefix", got)
	}
}

func TestDNS_MXAndTXTAnswerParsing(t *testing.T) {
	t.Run("MX data is everything after four fields", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "mx.yaml"), 0, "")
		o := DNS(context.Background(), DNSCheck{
			Target:        "example.com",
			RecordType:    "MX",
			ExpectAnswers: []string{"0 ."},
			MinAnswers:    1,
			Timeout:       time.Second,
			DigPath:       dig,
		})
		checkDNSClass(t, o, model.ResultOK)
	})

	t.Run("TXT retains its quotes", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "txt.yaml"), 0, "")
		o := DNS(context.Background(), DNSCheck{
			Target:        "example.com",
			RecordType:    "TXT",
			ExpectAnswers: []string{`"v=spf1 -all"`},
			MinAnswers:    2,
			Timeout:       time.Second,
			DigPath:       dig,
			RichMetadata:  true,
		})
		checkDNSClass(t, o, model.ResultOK)

		answers, ok := o.Metadata["dns_answers"].([]string)
		if !ok {
			t.Fatalf("dns_answers = %#v, want []string", o.Metadata["dns_answers"])
		}
		want := "example.com. 228 IN TXT \"v=spf1 -all\""
		if len(answers) != 2 || answers[0] != want {
			t.Errorf("dns_answers = %q, want the full TXT record %q first", answers, want)
		}
		if got := o.Metadata["dns_query_ms"]; got != int64(4) {
			t.Errorf("dns_query_ms = %#v, want 4 (response_time - query_time)", got)
		}
	})
}

func TestDNS_RCode(t *testing.T) {
	t.Run("NXDOMAIN with the default NOERROR is an assertion failure", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "nxdomain.yaml"), 0, "")
		o := DNS(context.Background(), DNSCheck{
			Target:     "this-does-not-exist-risu-test.invalid",
			RecordType: "A",
			Timeout:    time.Second,
			DigPath:    dig,
		})
		checkDNSClass(t, o, model.ResultAssertionFailed)
		if want := "status NXDOMAIN, want NOERROR"; !strings.Contains(o.Err, want) {
			t.Errorf("Err = %q, want it to contain %q", o.Err, want)
		}
	})

	t.Run("expected NXDOMAIN is healthy", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "nxdomain.yaml"), 0, "")
		o := DNS(context.Background(), DNSCheck{
			Target:      "this-does-not-exist-risu-test.invalid",
			RecordType:  "A",
			ExpectRCode: "NXDOMAIN",
			Timeout:     time.Second,
			DigPath:     dig,
		})
		checkDNSClass(t, o, model.ResultOK)
	})
}

func TestDNS_MinAnswers(t *testing.T) {
	t.Run("zero floor allows NODATA", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "nodata.yaml"), 0, "")
		o := DNS(context.Background(), DNSCheck{
			Target:     "example.com",
			RecordType: "AAAA",
			MinAnswers: 0,
			Timeout:    time.Second,
			DigPath:    dig,
		})
		checkDNSClass(t, o, model.ResultOK)
	})

	t.Run("floor one rejects NODATA", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "nodata.yaml"), 0, "")
		o := DNS(context.Background(), DNSCheck{
			Target:     "example.com",
			RecordType: "AAAA",
			MinAnswers: 1,
			Timeout:    time.Second,
			DigPath:    dig,
		})
		checkDNSClass(t, o, model.ResultAssertionFailed)
		if want := "got 0 answers, want at least 1"; !strings.Contains(o.Err, want) {
			t.Errorf("Err = %q, want it to contain %q", o.Err, want)
		}
	})
}

func TestDNS_ExpectAnswers(t *testing.T) {
	dig := fakeDig(t, dnsFixture(t, "cname.yaml"), 0, "")

	t.Run("case and trailing dot are ignored", func(t *testing.T) {
		for _, want := range []string{"edge.example.com", "EDGE.EXAMPLE.COM.", "Edge.Example.COM"} {
			t.Run(want, func(t *testing.T) {
				o := DNS(context.Background(), DNSCheck{
					Target:        "www.example.com",
					RecordType:    "CNAME",
					ExpectAnswers: []string{want},
					Timeout:       time.Second,
					DigPath:       dig,
				})
				checkDNSClass(t, o, model.ResultOK)
			})
		}
	})

	t.Run("absent data fails the assertion", func(t *testing.T) {
		o := DNS(context.Background(), DNSCheck{
			Target:        "www.example.com",
			RecordType:    "CNAME",
			ExpectAnswers: []string{"edge.example.net"},
			Timeout:       time.Second,
			DigPath:       dig,
		})
		checkDNSClass(t, o, model.ResultAssertionFailed)
		if want := `missing expected answer "edge.example.net"`; !strings.Contains(o.Err, want) {
			t.Errorf("Err = %q, want it to contain %q", o.Err, want)
		}
	})
}

func TestDNS_DigErrorIsUnreachable(t *testing.T) {
	// Real dig exits 9 when no server answers; classification must come from
	// the DIG_ERROR entry, not the exit code alone.
	dig := fakeDig(t, dnsFixture(t, "no_servers.yaml"), 9, "")
	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Server:     "1.1.1.1",
		Timeout:    time.Second,
		DigPath:    dig,
	})
	checkDNSClass(t, o, model.ResultUnreachable)
	if want := "no servers could be reached"; !strings.Contains(o.Err, want) {
		t.Errorf("Err = %q, want it to contain %q", o.Err, want)
	}
}

func TestDNS_ConfigErrors(t *testing.T) {
	t.Run("missing explicit dig path", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "dig")
		o := DNS(context.Background(), DNSCheck{
			Target:     "example.com",
			RecordType: "A",
			Timeout:    time.Second,
			DigPath:    missing,
		})
		checkDNSClass(t, o, model.ResultConfigError)
		if want := "dig not found"; !strings.Contains(o.Err, want) {
			t.Errorf("Err = %q, want it to contain %q", o.Err, want)
		}
	})

	t.Run("dig absent from PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		o := DNS(context.Background(), DNSCheck{
			Target:     "example.com",
			RecordType: "A",
			Timeout:    time.Second,
		})
		checkDNSClass(t, o, model.ResultConfigError)
		if want := "dig not found"; !strings.Contains(o.Err, want) {
			t.Errorf("Err = %q, want it to contain %q", o.Err, want)
		}
	})

	t.Run("empty target", func(t *testing.T) {
		o := DNS(context.Background(), DNSCheck{Target: "  ", RecordType: "A", Timeout: time.Second})
		checkDNSClass(t, o, model.ResultConfigError)
		if o.Err == "" {
			t.Error("Err is empty, want a diagnostic")
		}
	})

	t.Run("empty record type", func(t *testing.T) {
		o := DNS(context.Background(), DNSCheck{Target: "example.com", RecordType: " ", Timeout: time.Second})
		checkDNSClass(t, o, model.ResultConfigError)
		if o.Err == "" {
			t.Error("Err is empty, want a diagnostic")
		}
	})

	t.Run("negative timeout", func(t *testing.T) {
		o := DNS(context.Background(), DNSCheck{Target: "example.com", RecordType: "A", Timeout: -time.Second})
		checkDNSClass(t, o, model.ResultConfigError)
	})

	t.Run("unusable option is a config fault", func(t *testing.T) {
		dig := fakeDig(t, "Invalid option: +yaml\nUsage: dig [@global-server] ...\n", 1, "")
		o := DNS(context.Background(), DNSCheck{
			Target:     "example.com",
			RecordType: "A",
			Timeout:    time.Second,
			DigPath:    dig,
		})
		checkDNSClass(t, o, model.ResultConfigError)
		if !strings.Contains(o.Err, "Invalid option") {
			t.Errorf("Err = %q, want the captured dig diagnostic preserved", o.Err)
		}
	})
}

func TestDNS_UnparsableOutput(t *testing.T) {
	dig := fakeDig(t, dnsFixture(t, "banner_only.txt"), 0, "")
	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Timeout:    time.Second,
		DigPath:    dig,
	})
	checkDNSClass(t, o, model.ResultInternalError)
	if want := "invalid dig output"; !strings.Contains(o.Err, want) {
		t.Errorf("Err = %q, want it to contain %q", o.Err, want)
	}
}

func TestDNS_RichMetadata(t *testing.T) {
	t.Run("populated", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, "")
		o := DNS(context.Background(), DNSCheck{
			Target:       "example.com",
			RecordType:   "A",
			Timeout:      time.Second,
			DigPath:      dig,
			RichMetadata: true,
		})
		checkDNSClass(t, o, model.ResultOK)

		want := map[string]any{
			"dns_status":       "NOERROR",
			"dns_flags":        "qr rd ra ad",
			"dns_answer_count": 1,
			"dns_server":       "10.255.255.254",
			"dns_protocol":     "UDP",
			"dns_query_ms":     int64(12),
		}
		for key, value := range want {
			if got := o.Metadata[key]; !reflect.DeepEqual(got, value) {
				t.Errorf("Metadata[%q] = %#v, want %#v", key, got, value)
			}
		}
		answers, ok := o.Metadata["dns_answers"].([]string)
		if !ok || len(answers) != 1 {
			t.Fatalf("dns_answers = %#v, want one []string record", o.Metadata["dns_answers"])
		}
	})

	t.Run("off by default", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, "")
		o := DNS(context.Background(), DNSCheck{
			Target:     "example.com",
			RecordType: "A",
			Timeout:    time.Second,
			DigPath:    dig,
		})
		checkDNSClass(t, o, model.ResultOK)
		if len(o.Metadata) != 0 {
			t.Errorf("Metadata = %v, want empty when RichMetadata is false", o.Metadata)
		}
	})

	t.Run("answers are capped at 32 and 8 KiB", func(t *testing.T) {
		var yaml strings.Builder
		yaml.WriteString("- type: MESSAGE\n  message:\n    type: RECURSIVE_RESPONSE\n")
		yaml.WriteString("    socket_family: INET\n    socket_protocol: UDP\n")
		yaml.WriteString("    response_address: \"192.0.2.53\"\n")
		yaml.WriteString("    response_message_data:\n      status: NOERROR\n")
		yaml.WriteString("      flags: qr rd ra\n      ANSWER: 40\n      ANSWER_SECTION:\n")
		for i := 0; i < 40; i++ {
			fmt.Fprintf(&yaml, "        - 'example.com. 300 IN A 192.0.2.%d'\n", i+1)
		}
		dig := fakeDig(t, yaml.String(), 0, "")

		o := DNS(context.Background(), DNSCheck{
			Target:       "example.com",
			RecordType:   "A",
			Timeout:      time.Second,
			DigPath:      dig,
			RichMetadata: true,
		})
		checkDNSClass(t, o, model.ResultOK)

		answers, ok := o.Metadata["dns_answers"].([]string)
		if !ok || len(answers) != dnsMetadataAnswerLimit {
			t.Fatalf("len(dns_answers) = %d, want %d", len(answers), dnsMetadataAnswerLimit)
		}
		if got := o.Metadata["dns_answer_count"]; got != 40 {
			t.Errorf("dns_answer_count = %#v, want the uncapped count 40", got)
		}
		encoded, err := json.Marshal(o.Metadata)
		if err != nil {
			t.Fatalf("marshal metadata: %v", err)
		}
		if len(encoded) >= 8<<10 {
			t.Errorf("metadata is %d bytes, want < 8 KiB", len(encoded))
		}
	})
}

func TestDNS_Timeout(t *testing.T) {
	// exec replaces the shell with sleep, so the process the daemon kills is the
	// one holding the pipes; the script cannot leak a child and hang the test.
	dig := fakeDig(t, "", 0, "")
	if err := os.WriteFile(dig, []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatalf("rewrite fake dig: %v", err)
	}

	start := time.Now()
	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Timeout:    100 * time.Millisecond,
		DigPath:    dig,
	})
	elapsed := time.Since(start)

	checkDNSClass(t, o, model.ResultTimeout)
	if elapsed > 3*time.Second {
		t.Errorf("DNS took %s, want it bounded near the 100ms timeout", elapsed)
	}
}

func TestDNS_CancelledContext(t *testing.T) {
	dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	o := DNS(ctx, DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Timeout:    time.Second,
		DigPath:    dig,
	})
	checkDNSClass(t, o, model.ResultTimeout)
}

// TestDNS_NonZeroExitWithValidMessage pins the rule that a parsed MESSAGE is
// dig's verdict even when the process exited non-zero: assertions decide, not
// the exit code. The exit-code fallback applies only without a usable MESSAGE.
func TestDNS_NonZeroExitWithValidMessage(t *testing.T) {
	t.Run("matching NOERROR message is ok", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "a.yaml"), 1, "")
		o := DNS(context.Background(), DNSCheck{
			Target:        "example.com",
			RecordType:    "A",
			ExpectRCode:   "NOERROR",
			ExpectAnswers: []string{"93.184.216.34"},
			MinAnswers:    1,
			Timeout:       time.Second,
			DigPath:       dig,
		})
		checkDNSClass(t, o, model.ResultOK)
	})

	t.Run("NXDOMAIN message still fails the rcode assertion", func(t *testing.T) {
		dig := fakeDig(t, dnsFixture(t, "nxdomain.yaml"), 1, "")
		o := DNS(context.Background(), DNSCheck{
			Target:     "this-does-not-exist-risu-test.invalid",
			RecordType: "A",
			Timeout:    time.Second,
			DigPath:    dig,
		})
		checkDNSClass(t, o, model.ResultAssertionFailed)
		if want := "status NXDOMAIN, want NOERROR"; !strings.Contains(o.Err, want) {
			t.Errorf("Err = %q, want it to contain %q", o.Err, want)
		}
	})
}

// TestDNS_NonZeroExitWithoutMessageIsUnreachable pins the exit-code fallback
// when dig produces no YAML at all.
func TestDNS_NonZeroExitWithoutMessageIsUnreachable(t *testing.T) {
	// No stdout at all: there is no MESSAGE and no DIG_ERROR, so the exit code
	// is the only evidence dig has, and it must map to unreachable.
	dig := fakeDig(t, "", 2, "")
	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Timeout:    time.Second,
		DigPath:    dig,
	})
	checkDNSClass(t, o, model.ResultUnreachable)
	if want := "dig exited 2"; !strings.Contains(o.Err, want) {
		t.Errorf("Err = %q, want it to contain %q", o.Err, want)
	}
}

// TestDNS_TimeArgRoundsUp pins BIND's integer +time requirement: a fractional
// timeout rounds up to the next whole second, with 1 as the floor. The context
// still enforces the exact deadline, so the rounding never extends the check.
func TestDNS_TimeArgRoundsUp(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		want    string
	}{
		{"1.5s rounds up to 2", 1500 * time.Millisecond, "+time=2"},
		{"sub-second rounds up to 1", 900 * time.Millisecond, "+time=1"},
		{"90s clamps to 60", 90 * time.Second, "+time=60"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			argvPath := filepath.Join(t.TempDir(), "argv")
			dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, argvPath)

			o := DNS(context.Background(), DNSCheck{
				Target:     "example.com",
				RecordType: "A",
				Timeout:    tt.timeout,
				DigPath:    dig,
			})
			checkDNSClass(t, o, model.ResultOK)

			found := false
			for _, arg := range readArgv(t, argvPath) {
				if arg == tt.want {
					found = true
				}
			}
			if !found {
				t.Errorf("dig argv = %q, want %q", readArgv(t, argvPath), tt.want)
			}
		})
	}
}

// TestDNS_MetadataBoundsHugeFields exercises every individual field bound and
// the final 8 KiB guard with values far larger than any real dig response.
func TestDNS_MetadataBoundsHugeFields(t *testing.T) {
	huge := strings.Repeat("x", 5000)

	var fixture strings.Builder
	fixture.WriteString("- type: MESSAGE\n  message:\n    type: RECURSIVE_RESPONSE\n")
	fmt.Fprintf(&fixture, "    socket_protocol: %q\n", huge)
	fmt.Fprintf(&fixture, "    response_address: %q\n", huge)
	fixture.WriteString("    response_message_data:\n")
	fmt.Fprintf(&fixture, "      status: %q\n", huge)
	fmt.Fprintf(&fixture, "      flags: %q\n", huge)
	fixture.WriteString("      ANSWER: 40\n      ANSWER_SECTION:\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&fixture, "        - 'example.com. 300 IN TXT %s'\n", strings.Repeat("y", 1000))
	}
	dig := fakeDig(t, fixture.String(), 0, "")

	o := DNS(context.Background(), DNSCheck{
		Target:       "example.com",
		RecordType:   "TXT",
		ExpectRCode:  huge,
		Timeout:      time.Second,
		DigPath:      dig,
		RichMetadata: true,
	})
	checkDNSClass(t, o, model.ResultOK)

	encoded, err := json.Marshal(o.Metadata)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if len(encoded) >= dnsMetadataTotalLimit {
		t.Errorf("metadata is %d bytes, want < %d", len(encoded), dnsMetadataTotalLimit)
	}
	for key, limit := range map[string]int{
		"dns_status":   dnsStatusLimit,
		"dns_flags":    dnsFlagsLimit,
		"dns_server":   dnsServerLimit,
		"dns_protocol": dnsProtocolLimit,
	} {
		got, ok := o.Metadata[key].(string)
		if !ok {
			t.Fatalf("Metadata[%q] = %#v, want string", key, o.Metadata[key])
		}
		if len(got) > limit {
			t.Errorf("len(Metadata[%q]) = %d, want <= %d", key, len(got), limit)
		}
	}
	answers, ok := o.Metadata["dns_answers"].([]string)
	if !ok {
		t.Fatalf("dns_answers = %#v, want []string", o.Metadata["dns_answers"])
	}
	if len(answers) > dnsMetadataAnswerLimit {
		t.Errorf("len(dns_answers) = %d, want <= %d", len(answers), dnsMetadataAnswerLimit)
	}
	for _, record := range answers {
		if len(record) > dnsAnswerLimit {
			t.Errorf("len(answer) = %d, want <= %d", len(record), dnsAnswerLimit)
		}
	}
	if got := o.Metadata["dns_answer_count"]; got != 40 {
		t.Errorf("dns_answer_count = %#v, want the uncapped count 40", got)
	}
}

// TestFitDNSMetadataDropsAnswersThenOptionalFields drives the guard directly:
// an oversized map loses dns_answers first, then optional fields, and always
// ends strictly below the 8 KiB cap while keeping dns_answer_count.
func TestFitDNSMetadataDropsAnswersThenOptionalFields(t *testing.T) {
	answers := make([]string, 40)
	for i := range answers {
		answers[i] = strings.Repeat("a", 300)
	}
	big := strings.Repeat("b", 3000)
	md := map[string]any{
		"dns_status":       big,
		"dns_flags":        big,
		"dns_answer_count": 40,
		"dns_answers":      answers,
		"dns_server":       big,
		"dns_protocol":     big,
		"dns_query_ms":     int64(5),
	}
	if size := dnsMetadataSize(md); size <= dnsMetadataTotalLimit {
		t.Fatalf("test setup: metadata is %d bytes, want an oversized map", size)
	}
	// Without answers the optional fields alone still exceed the cap, so the
	// guard cannot stop after the first drop.
	withoutAnswers := map[string]any{
		"dns_status":       big,
		"dns_flags":        big,
		"dns_answer_count": 40,
		"dns_server":       big,
		"dns_protocol":     big,
		"dns_query_ms":     int64(5),
	}
	if size := dnsMetadataSize(withoutAnswers); size <= dnsMetadataTotalLimit {
		t.Fatalf("test setup: optional fields are %d bytes, want an oversized map", size)
	}

	fit := fitDNSMetadata(md)

	if _, ok := fit["dns_answers"]; ok {
		t.Error("dns_answers survived; want it dropped first")
	}
	if _, ok := fit["dns_flags"]; ok {
		t.Error("dns_flags survived; want optional fields dropped until the map fits")
	}
	if got := fit["dns_answer_count"]; got != 40 {
		t.Errorf("dns_answer_count = %#v, want 40 kept", got)
	}
	if size := dnsMetadataSize(fit); size >= dnsMetadataTotalLimit {
		t.Errorf("metadata is %d bytes, want strictly < %d", size, dnsMetadataTotalLimit)
	}
}

// dnsFakeDig installs the existing fake dig helper and returns its path and the
// argv file it records, so the test can prove whether dig was invoked.
func dnsFakeDig(t *testing.T, fixture string) (dig, argvPath string) {
	t.Helper()

	argvPath = filepath.Join(t.TempDir(), "argv")
	return fakeDig(t, fixture, 0, argvPath), argvPath
}

// TestDNS_PrivateServerBlocked pins the policy for a configured resolver: the
// server address is checked before dig runs, and a blocked server is a
// configuration fault.
func TestDNS_PrivateServerBlocked(t *testing.T) {
	dig, argvPath := dnsFakeDig(t, dnsFixture(t, "a.yaml"))

	o := DNS(context.Background(), DNSCheck{
		Target:       "example.com",
		RecordType:   "A",
		Server:       "127.0.0.1",
		Timeout:      testTimeout,
		DigPath:      dig,
		AllowPrivate: false,
	})
	checkDNSClass(t, o, model.ResultConfigError)
	if !strings.Contains(o.Err, "blocked private address") {
		t.Errorf("Err = %q, want it to contain %q", o.Err, "blocked private address")
	}
	if _, err := os.Stat(argvPath); err == nil {
		t.Error("fake dig recorded an invocation; a blocked server must not be dialled")
	}
}

// TestDNS_ServerPinnedToNumericAddress proves dig never re-resolves the
// configured server: a literal is passed through and a name is pinned to the
// numeric address the policy validated.
func TestDNS_ServerPinnedToNumericAddress(t *testing.T) {
	t.Run("literal server", func(t *testing.T) {
		dig, argvPath := dnsFakeDig(t, dnsFixture(t, "a.yaml"))

		o := DNS(context.Background(), DNSCheck{
			Target:       "example.com",
			RecordType:   "A",
			Server:       "127.0.0.1",
			Timeout:      testTimeout,
			DigPath:      dig,
			AllowPrivate: true,
		})
		checkDNSClass(t, o, model.ResultOK)
		if got := readArgv(t, argvPath)[0]; got != "@127.0.0.1" {
			t.Errorf("dig argv[0] = %q, want @127.0.0.1", got)
		}
	})

	t.Run("name is pinned", func(t *testing.T) {
		dig, argvPath := dnsFakeDig(t, dnsFixture(t, "a.yaml"))

		o := DNS(context.Background(), DNSCheck{
			Target:       "example.com",
			RecordType:   "A",
			Server:       "localhost",
			Timeout:      testTimeout,
			DigPath:      dig,
			AllowPrivate: true,
		})
		checkDNSClass(t, o, model.ResultOK)

		got := readArgv(t, argvPath)
		if len(got) == 0 {
			t.Fatal("fake dig recorded no argv")
		}
		if !strings.HasPrefix(got[0], "@") {
			t.Fatalf("dig argv[0] = %q, want an @<ip> argument", got[0])
		}
		if strings.Contains(got[0], "localhost") {
			t.Errorf("dig argv[0] = %q, want the pinned numeric address, not the name", got[0])
		}
		if net.ParseIP(strings.TrimPrefix(got[0], "@")) == nil {
			t.Errorf("dig argv[0] = %q, want a numeric address", got[0])
		}
	})
}

// TestDNS_UnresolvableServerIsNotInvoked: a server name the resolver rejects is
// `unreachable` and dig is never started. Passing the name on would let dig
// resolve it with libc semantics, bypassing the address policy. An over-long
// name is rejected by the resolver before any network access, so the test stays
// hermetic.
func TestDNS_UnresolvableServerIsNotInvoked(t *testing.T) {
	dig, argvPath := dnsFakeDig(t, dnsFixture(t, "no_servers.yaml"))
	unresolvable := strings.Repeat("a", 300)

	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Server:     unresolvable,
		Timeout:    testTimeout,
		DigPath:    dig,
	})
	checkDNSClass(t, o, model.ResultUnreachable)
	if strings.Contains(o.Err, "blocked private address") {
		t.Errorf("Err = %q, want a resolution diagnostic, not a blocked-address one", o.Err)
	}
	if !strings.Contains(o.Err, "resolution") {
		t.Errorf("Err = %q, want it to name the resolution failure", o.Err)
	}
	requireNoInvocation(t, argvPath)
}

// TestDNS_PrivateServerAllowed proves the opt-in runs the check through the
// fake dig with the loopback resolver passed as @127.0.0.1.
func TestDNS_PrivateServerAllowed(t *testing.T) {
	dig, argvPath := dnsFakeDig(t, dnsFixture(t, "a.yaml"))

	o := DNS(context.Background(), DNSCheck{
		Target:       "example.com",
		RecordType:   "A",
		Server:       "127.0.0.1",
		ExpectRCode:  "NOERROR",
		MinAnswers:   1,
		Timeout:      testTimeout,
		DigPath:      dig,
		AllowPrivate: true,
	})
	checkDNSClass(t, o, model.ResultOK)

	got := readArgv(t, argvPath)
	if len(got) == 0 || got[0] != "@127.0.0.1" {
		t.Errorf("dig argv = %q, want the first element to be @127.0.0.1", got)
	}
}

// fakeDigEnvProbe writes a fake dig that records whether RISU_CHECK_ENV_MARKER
// reached its environment, then emits fixture and exits with code. The record
// goes to reportPath, which the test reads after the child has exited; the
// +yaml stdout is left untouched so the checker still parses it.
func fakeDigEnvProbe(t *testing.T, fixture string, code int, reportPath string) string {
	t.Helper()

	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	fmt.Fprintf(&b,
		"if [ -n \"${RISU_CHECK_ENV_MARKER+x}\" ]; then printf '%%s' \"$RISU_CHECK_ENV_MARKER\" > %s; else printf 'unset' > %s; fi\n",
		shellQuote(reportPath), shellQuote(reportPath))
	if !strings.HasSuffix(fixture, "\n") {
		fixture += "\n"
	}
	b.WriteString("cat <<'RISU_STDOUT'\n")
	b.WriteString(fixture)
	b.WriteString("RISU_STDOUT\n")
	fmt.Fprintf(&b, "exit %d\n", code)

	path := filepath.Join(t.TempDir(), "dig")
	if err := os.WriteFile(path, []byte(b.String()), 0o755); err != nil {
		t.Fatalf("write fake dig: %v", err)
	}
	return path
}

// TestDNS_DigEnvironmentIsAllowlisted pins the child environment: a variable the
// daemon sets but the §5.3 allowlist omits must never reach dig. The stub
// records what it saw and still emits a parsable +yaml answer, so the check
// must pass on the fixture.
func TestDNS_DigEnvironmentIsAllowlisted(t *testing.T) {
	t.Setenv("RISU_CHECK_ENV_MARKER", "test-marker-value")

	reportPath := filepath.Join(t.TempDir(), "env-report")
	dig := fakeDigEnvProbe(t, dnsFixture(t, "a.yaml"), 0, reportPath)

	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Timeout:    testTimeout,
		DigPath:    dig,
	})
	checkDNSClass(t, o, model.ResultOK)

	report, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read env report: %v", err)
	}
	if got := string(report); got != "unset" {
		t.Errorf("dig saw RISU_CHECK_ENV_MARKER = %q, want it stripped by the allowlist", got)
	}
}
