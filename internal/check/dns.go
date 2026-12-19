package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

const (
	// dnsCaptureLimit bounds each captured stream independently, so a
	// misbehaving `dig` cannot make the daemon buffer unbounded output (§3.1).
	// Excess bytes are discarded rather than failing the check; a diagnostic is
	// capped again by bounded.
	dnsCaptureLimit = 64 << 10

	// dnsWaitDelay bounds how long Wait keeps reading the stdout/stderr pipes
	// after the context is done or the process exits. It matters when a killed
	// `dig` leaves a child holding a pipe open: without it, Wait could block
	// past the deadline (§3.1).
	dnsWaitDelay = time.Second

	// dnsDefaultRCode is the status a check accepts when ExpectRCode is empty.
	// The configuration layer supplies NOERROR explicitly; the checker keeps
	// the same default so a direct caller can never accidentally accept an
	// error response.
	dnsDefaultRCode = "NOERROR"

	// dnsMetadataAnswerLimit bounds dns_answers to the first 32 records (§5.5).
	dnsMetadataAnswerLimit = 32

	// dnsMetadataByteLimit keeps the answers array well inside the 8 KiB
	// metadata bound even when records are unusually long (TXT records can be
	// hundreds of bytes each). dns_answer_count still reports the true count.
	dnsMetadataByteLimit = 6 << 10

	// dnsMetadataTotalLimit is the hard cap on the JSON-encoded metadata map
	// (§5.5). If the individually bounded fields still exceed it, dns_answers
	// is dropped and then optional fields are removed until it fits.
	dnsMetadataTotalLimit = 8 << 10

	// Per-field bounds keep a hostile or broken dig response from inflating
	// one metadata value without limit.
	dnsStatusLimit   = 64
	dnsFlagsLimit    = 128
	dnsServerLimit   = 255
	dnsProtocolLimit = 16
	dnsAnswerLimit   = 255

	// dnsMinTimeSeconds and dnsMaxTimeSeconds clamp the +time option. BIND
	// requires an integer number of seconds; the checker rounds up to a whole
	// second, with 1 as the floor and 60 as the ceiling. The process context
	// still enforces the caller's exact deadline.
	dnsMinTimeSeconds = 1
	dnsMaxTimeSeconds = 60
)

// DNSCheck is the type-specific input of a DNS check (§5.2). It is a plain
// struct, deliberately independent of internal/config, so the engine can fill
// it from a resolved monitor without an import cycle.
//
// The check shells out to `dig` with an explicit argument array and reads its
// `+yaml` output. It never uses a shell and never performs its own resolution.
type DNSCheck struct {
	// Target is the name to query. It is required; empty is a config_error.
	Target string
	// RecordType is the query type, for example "A" or "MX". The caller
	// uppercases it; empty is a config_error.
	RecordType string
	// Server is an optional resolver. When non-empty it is resolved and
	// validated once, then passed as @<numeric-address>; a literal becomes the
	// numeric spelling of the parsed address. The leading "@" is accepted but
	// not required.
	Server string
	// ExpectRCode is the accepted response status, for example "NOERROR" or
	// "NXDOMAIN". The caller uppercases it; "" means NOERROR. The comparison is
	// case-insensitive.
	ExpectRCode string
	// ExpectAnswers lists data values that must all appear among the answer
	// records. Comparison is case-insensitive and ignores one trailing dot on
	// either side. Empty entries are ignored.
	ExpectAnswers []string
	// MinAnswers is the minimum number of answer records. Zero allows NODATA;
	// negative is a config_error.
	MinAnswers int
	// Timeout bounds the whole invocation. Zero means DefaultTimeout; negative
	// is a config_error.
	Timeout time.Duration
	// DigPath is the dig executable to run. "" means look up "dig" in PATH;
	// an explicit path is used verbatim.
	DigPath string
	// RichMetadata asks for the parsed dig message fields to be recorded in
	// Metadata. When false no fields are recorded and Metadata stays empty.
	RichMetadata bool
	// AllowPrivate permits Server, when set, to resolve to a private address
	// (loopback, RFC1918, CGNAT, link-local, ULA or unspecified). It is the
	// resolved per-monitor allow_private and defaults to false; the guard is
	// applied before dig is invoked. Target is not connected to and is not
	// checked.
	AllowPrivate bool
	// Source is passed to dig as -b <address>, selecting the source address of
	// the query socket. nil adds no argument, so dig uses the route default.
	Source *netguard.Source
}

// DNS executes one DNS check through the host's `dig` and classifies the
// outcome per §5.2:
//
//   - every configured assertion passed        -> ResultOK, OK=true
//   - status, answer-count or answer mismatch  -> ResultAssertionFailed
//   - DIG_ERROR "no servers could be reached", -> ResultUnreachable
//     a non-zero exit without a parsed message
//   - unusable option or missing binary text   -> ResultConfigError
//   - deadline exceeded / process killed       -> ResultTimeout
//   - unresolvable server (never dialled)      -> ResultUnreachable,
//     or ResultTimeout when the caller's
//     bound expired during resolution
//   - malformed configuration (empty target    -> ResultConfigError
//     or record type, negative timeout/count,
//     missing dig)
//   - unparseable YAML or no YAML entries      -> ResultInternalError
//   - panic inside the checker                 -> ResultInternalError
//
// Classification follows dig's structured output first and its stderr second,
// never the exit code alone. `dig` exits 0 for NXDOMAIN (a valid response) and
// non-zero when no server answered, so the exit code cannot decide health.
//
// A DIG_ERROR entry is inspected before assertions: a resolver failure is an
// execution error, not an assertion miss. Output is read only through capped
// writers, and rich metadata are bounded to 32 answers and a byte budget.
//
// The checker performs no retries and holds no package-level mutable state, so
// it is safe for concurrent use.
func DNS(ctx context.Context, c DNSCheck) (out Outcome) {
	// §3.2: a monitor fault must not crash the daemon. A panic inside the
	// checker surfaces as the §5.4.3 internal_error class instead.
	defer func() {
		if r := recover(); r != nil {
			out = result(model.ResultInternalError, 0, fmt.Sprintf("panic: %v", r))
		}
	}()

	if ctx == nil {
		ctx = context.Background()
	}

	timeout := c.Timeout
	switch {
	case timeout < 0:
		return configError("timeout must not be negative")
	case timeout == 0:
		timeout = DefaultTimeout
	}

	if c.MinAnswers < 0 {
		return configError("min answers must not be negative")
	}

	target := strings.TrimSpace(c.Target)
	if target == "" {
		return configError("empty target")
	}
	recordType := strings.TrimSpace(c.RecordType)
	if recordType == "" {
		return configError("empty record type")
	}

	expectRCode := strings.TrimSpace(c.ExpectRCode)
	if expectRCode == "" {
		expectRCode = dnsDefaultRCode
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The source binds dig's query socket through -b, so it is judged before
	// dig is looked up or launched: a broadcast or non-unicast address is a
	// bind fault, not an unreachable server.
	if c.Source != nil {
		if err := netguard.ValidateSource(c.Source); err != nil {
			return configError(err.Error())
		}
	}

	server := strings.TrimPrefix(strings.TrimSpace(c.Server), "@")
	if server != "" {
		// The resolver is dialled by dig, so its address is subject to the
		// private-target policy. Pin resolves the configured server once and
		// hands dig the validated numeric address as @<ip>; dig is never given
		// a name, which it would resolve with libc/NSS semantics and could
		// therefore reach an address the policy never saw. This applies with
		// AllowPrivate too: Pin still resolves, it only skips the policy check.
		// The query target itself is not connected to and stays unguarded.
		//
		// The configured source selects the server's family for the same reason
		// it does for ICMP: a source of the other family cannot bind.
		//
		// A resolution failure never falls back to the name: a blocked address
		// is a configuration fault, an expired caller bound is a timeout, and
		// anything else is unreachable (§5.2).
		ip, pinErr := netguard.Pin(runCtx, server, c.AllowPrivate, c.Source)
		if pinErr != nil {
			if errors.Is(pinErr, netguard.ErrBlockedPrivate) {
				return configError(pinErr.Error())
			}
			if runCtx.Err() != nil ||
				errors.Is(pinErr, context.DeadlineExceeded) || errors.Is(pinErr, context.Canceled) {
				return result(model.ResultTimeout, 0, "resolving the server timed out")
			}
			// The lookup itself binds the configured source. A source the host
			// does not carry fails at that bind, which is a configuration
			// fault, not an unreachable server.
			if netguard.IsBindFailure(pinErr) {
				return configError(pinErr.Error())
			}
			return result(model.ResultUnreachable, 0,
				fmt.Sprintf("resolution failed for server %s: %v", server, pinErr))
		}
		server = ip
	}

	path, err := resolveDigPath(c.DigPath)
	if err != nil {
		return configError("dig not found: " + err.Error())
	}

	// The name and the type are option values, not positionals: a target that
	// looks like a dig option cannot be read as one. -r stops ~/.digrc from
	// injecting options of its own.
	args := make([]string, 0, 12)
	if server != "" {
		args = append(args, "@"+server)
	}
	// -b binds the query socket to the configured source. It must precede the
	// -q option that carries the query name, so the name stays an option value
	// and can never be read as a positional.
	if c.Source != nil {
		args = append(args, "-b", c.Source.String())
	}
	args = append(args,
		"-q", target,
		"-t", recordType,
		"-r",
		"+yaml",
		"+time="+dnsTimeArg(timeout),
		"+tries=1",
	)

	stdout := &cappedWriter{limit: dnsCaptureLimit}
	stderr := &cappedWriter{limit: dnsCaptureLimit}

	cmd := exec.CommandContext(runCtx, path, args...)
	cmd.Env = scriptEnv()
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = dnsWaitDelay

	start := time.Now()
	err = cmd.Run()
	elapsed := time.Since(start)

	stdoutText := stdout.String()
	stderrText := stderr.String()

	if runCtx.Err() != nil ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return result(model.ResultTimeout, elapsed,
			dnsTimeoutDiagnostic(timeout, stderrText))
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return result(model.ResultTimeout, elapsed, "dig did not close its output before the deadline")
	}

	parsed, parseErr := parseDigYAML(stdoutText)

	if err != nil {
		// A process that never started has no verdict to report: absence, a
		// non-executable file or a bad interpreter is a configuration fault.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return result(model.ResultConfigError, elapsed,
				firstNonEmpty(strings.TrimSpace(stderrText), err.Error()))
		}
		// A valid MESSAGE is dig's verdict even when the process exited
		// non-zero: dig sometimes reports a partial failure with +tries and
		// still returns a usable response. Only when there is no MESSAGE to
		// assert on does the exit code decide (DIG_ERROR, empty or unparseable
		// output means dig never got an answer).
		if parseErr != nil || parsed.digErr != "" || !parsed.hasMessage {
			// An unusable option or a missing binary is a configuration fault,
			// whichever stream carries the text. It is only consulted when the
			// output did not produce a usable MESSAGE, so a TXT record that
			// happens to contain the word "invalid option" cannot reclassify a
			// healthy check.
			if isDNSConfigFault(stdoutText) || isDNSConfigFault(stderrText) {
				return result(model.ResultConfigError, elapsed,
					firstNonEmpty(strings.TrimSpace(stderrText), strings.TrimSpace(stdoutText), err.Error()))
			}
			if parseErr == nil && parsed.digErr != "" {
				return result(model.ResultUnreachable, elapsed, parsed.digErr)
			}
			return result(model.ResultUnreachable, elapsed,
				dnsUnreachableDiagnostic(target, exitErr.ExitCode(), stdoutText, stderrText))
		}
	} else {
		if parseErr != nil {
			if isDNSConfigFault(stdoutText) || isDNSConfigFault(stderrText) {
				return result(model.ResultConfigError, elapsed,
					firstNonEmpty(strings.TrimSpace(stderrText), strings.TrimSpace(stdoutText), parseErr.Error()))
			}
			return result(model.ResultInternalError, elapsed,
				dnsInvalidOutputDiagnostic(parseErr, stdoutText, stderrText))
		}
		if parsed.digErr != "" {
			return result(model.ResultUnreachable, elapsed, parsed.digErr)
		}
	}

	out = result(model.ResultOK, elapsed, "")
	if c.RichMetadata {
		out.Metadata = dnsMetadata(parsed)
	}

	if !strings.EqualFold(parsed.status, expectRCode) {
		return dnsAssertionFailure(out, fmt.Sprintf("status %s, want %s", parsed.status, expectRCode))
	}
	if len(parsed.answers) < c.MinAnswers {
		return dnsAssertionFailure(out,
			fmt.Sprintf("got %d answers, want at least %d", len(parsed.answers), c.MinAnswers))
	}
	for _, want := range c.ExpectAnswers {
		if strings.TrimSpace(want) == "" {
			continue
		}
		if !dnsHasAnswer(parsed.answers, want) {
			return dnsAssertionFailure(out, fmt.Sprintf("missing expected answer %q", want))
		}
	}

	return out
}

// dnsAssertionFailure turns a successful parse into an assertion_failed outcome
// while keeping any rich metadata already extracted.
func dnsAssertionFailure(out Outcome, msg string) Outcome {
	failed := result(model.ResultAssertionFailed, out.Latency, msg)
	failed.Metadata = out.Metadata
	return failed
}

// resolveDigPath applies the "dig from PATH" rule. An explicit path is used
// verbatim; an empty path goes through exec.LookPath so a missing binary
// produces the cli.md-style `exec: "dig": executable file not found in $PATH`
// diagnostic rather than a fork error.
func resolveDigPath(configured string) (string, error) {
	if configured != "" {
		// A path that does not exist is a configuration fault. Checking it here
		// yields the same "dig not found" diagnostic as the LookPath branch
		// instead of a fork/exec error later.
		if strings.ContainsRune(configured, os.PathSeparator) {
			if _, err := os.Stat(configured); err != nil {
				return "", err
			}
		}
		return configured, nil
	}
	return exec.LookPath("dig")
}

// dnsTimeArg renders the +time option. BIND requires an integer number of
// seconds, so a fractional timeout is rounded up; the context still enforces
// the exact deadline. The value is clamped to 1..60.
func dnsTimeArg(timeout time.Duration) string {
	seconds := int(math.Ceil(timeout.Seconds()))
	if seconds < dnsMinTimeSeconds {
		seconds = dnsMinTimeSeconds
	}
	if seconds > dnsMaxTimeSeconds {
		seconds = dnsMaxTimeSeconds
	}
	return strconv.Itoa(seconds)
}

// digEntry is one element of dig's +yaml sequence. Message is decoded as any
// because the shape depends on Type: a mapping for MESSAGE and a string for
// DIG_ERROR. yaml.v3 resolves !!timestamp scalars to time.Time while decoding
// into any, so no custom tag handling is needed.
type digEntry struct {
	Type    string `yaml:"type"`
	Message any    `yaml:"message"`
}

// digResult is the part of a dig response the checker uses.
type digResult struct {
	status       string
	flags        string
	answers      []string
	server       string
	protocol     string
	queryTime    time.Time
	responseTime time.Time
	digErr       string
	hasMessage   bool
}

// parseDigYAML strips dig's leading ";" banner and parses the remaining YAML.
// dig prints the banner even with +yaml, so the first line starting with "- "
// (or a "---" document marker) is where the sequence begins. A parse without a
// MESSAGE and without a DIG_ERROR entry is an error: there is nothing to
// classify.
func parseDigYAML(output string) (digResult, error) {
	var result digResult

	body, ok := stripDigBanner(output)
	if !ok {
		return result, errors.New("no YAML sequence in dig output")
	}

	var entries []digEntry
	if err := yaml.Unmarshal([]byte(body), &entries); err != nil {
		return digResult{}, err
	}
	if len(entries) == 0 {
		return digResult{}, errors.New("empty YAML sequence in dig output")
	}

	for _, entry := range entries {
		switch {
		case strings.EqualFold(entry.Type, "DIG_ERROR"):
			result.digErr = digErrorMessage(entry.Message)
		case strings.EqualFold(entry.Type, "MESSAGE"):
			msg, ok := entry.Message.(map[string]any)
			if !ok {
				continue
			}
			result.hasMessage = true
			parseDigMessage(msg, &result)
		}
	}

	if result.digErr != "" {
		return result, nil
	}
	if !result.hasMessage {
		return digResult{}, errors.New("dig output has no MESSAGE or DIG_ERROR entry")
	}
	return result, nil
}

// stripDigBanner returns the YAML portion of dig's output. Banner lines start
// with ";" and end with the first sequence entry ("- ...") or document marker.
func stripDigBanner(output string) (string, bool) {
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- ") || trimmed == "-" || strings.HasPrefix(trimmed, "---") {
			return strings.Join(lines[i:], "\n"), true
		}
	}
	return "", false
}

// digErrorMessage extracts a DIG_ERROR diagnostic. Real dig emits a multiline
// scalar; a mapping is tolerated defensively but not expected.
func digErrorMessage(message any) string {
	switch v := message.(type) {
	case string:
		return strings.TrimSpace(v)
	case nil:
		return "dig reported an error"
	default:
		return bounded(fmt.Sprintf("%v", v))
	}
}

// parseDigMessage copies the fields the checker uses out of a decoded MESSAGE
// mapping. Missing or oddly typed fields stay zero-valued; assertions then see
// an empty status or no answers rather than a panic.
func parseDigMessage(msg map[string]any, result *digResult) {
	result.server = digString(msg, "response_address")
	result.protocol = digString(msg, "socket_protocol")
	result.queryTime = digTime(msg, "query_time")
	result.responseTime = digTime(msg, "response_time")

	data, ok := msg["response_message_data"].(map[string]any)
	if !ok {
		return
	}
	result.status = digString(data, "status")
	result.flags = digString(data, "flags")
	for _, record := range digStrings(data["ANSWER_SECTION"]) {
		result.answers = append(result.answers, record)
	}
}

// digString returns a string field from a decoded YAML mapping.
func digString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// digTime returns a timestamp field. yaml.v3 decodes !!timestamp into time.Time
// when the destination is any; a string is accepted as a fallback so an
// implementation that quotes the value does not break parsing.
func digTime(m map[string]any, key string) time.Time {
	switch v := m[key].(type) {
	case time.Time:
		return v
	case string:
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return t
		}
	}
	return time.Time{}
}

// digStrings normalises a YAML sequence into strings, accepting both the
// []any that decoding into any produces and a direct []string.
func digStrings(v any) []string {
	switch seq := v.(type) {
	case []string:
		return seq
	case []any:
		out := make([]string, 0, len(seq))
		for _, item := range seq {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// dnsAnswerData returns the record data: everything after the fourth
// whitespace-separated field (name, TTL, class, type). A record with fewer than
// four fields has no data and yields "".
func dnsAnswerData(record string) string {
	fields := strings.Fields(record)
	if len(fields) <= 4 {
		return ""
	}
	return strings.Join(fields[4:], " ")
}

// dnsHasAnswer reports whether any answer's data matches want. Comparison is
// case-insensitive and ignores one trailing dot on both sides, so
// "Edge.Example.COM." matches "edge.example.com".
func dnsHasAnswer(answers []string, want string) bool {
	normalizedWant := normalizeDNSValue(want)
	for _, record := range answers {
		if normalizeDNSValue(dnsAnswerData(record)) == normalizedWant {
			return true
		}
	}
	return false
}

// normalizeDNSValue applies the expect_answers comparison rules: trim space,
// lowercase, and drop one trailing dot.
func normalizeDNSValue(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	return strings.TrimSuffix(s, ".")
}

// dnsMetadata builds the rich metadata map. The status, flags and answer
// records come straight from dig, each bounded to its field limit;
// dns_answer_count is the true count before the record caps are applied.
func dnsMetadata(r digResult) map[string]any {
	md := map[string]any{
		"dns_status":       dnsField(r.status, dnsStatusLimit),
		"dns_flags":        dnsField(r.flags, dnsFlagsLimit),
		"dns_answer_count": len(r.answers),
		"dns_answers":      dnsMetadataAnswers(r.answers),
		"dns_server":       dnsField(r.server, dnsServerLimit),
		"dns_protocol":     dnsField(r.protocol, dnsProtocolLimit),
	}
	if !r.queryTime.IsZero() && !r.responseTime.IsZero() {
		ms := r.responseTime.Sub(r.queryTime).Milliseconds()
		if ms < 0 {
			ms = 0
		}
		md["dns_query_ms"] = ms
	}
	return fitDNSMetadata(md)
}

// fitDNSMetadata enforces the hard 8 KiB metadata cap. The individual field
// bounds should keep the map well below it; this guard is the backstop for long
// answers or an unexpectedly large field. dns_answer_count always survives.
func fitDNSMetadata(md map[string]any) map[string]any {
	if dnsMetadataSize(md) < dnsMetadataTotalLimit {
		return md
	}
	delete(md, "dns_answers")
	if dnsMetadataSize(md) < dnsMetadataTotalLimit {
		return md
	}
	for _, key := range []string{"dns_query_ms", "dns_flags", "dns_server", "dns_protocol", "dns_status"} {
		delete(md, key)
		if dnsMetadataSize(md) < dnsMetadataTotalLimit {
			break
		}
	}
	return md
}

// dnsMetadataSize returns the JSON-encoded size of the metadata map.
func dnsMetadataSize(md map[string]any) int {
	encoded, err := json.Marshal(md)
	if err != nil {
		return 0
	}
	return len(encoded)
}

// dnsMetadataAnswers caps the answer list at 32 records of at most 255 bytes
// each, then applies the 6 KiB aggregate budget. The budget is measured on the
// JSON-encoded record length, because escaping quotes or backslashes can make a
// stored record larger than its raw string. dns_answer_count reports the
// uncapped count.
func dnsMetadataAnswers(answers []string) []string {
	if len(answers) > dnsMetadataAnswerLimit {
		answers = answers[:dnsMetadataAnswerLimit]
	}
	out := make([]string, 0, len(answers))
	size := 0
	for _, record := range answers {
		record = dnsField(record, dnsAnswerLimit)
		encoded, err := json.Marshal(record)
		if err != nil {
			continue
		}
		if size+len(encoded) > dnsMetadataByteLimit {
			break
		}
		out = append(out, record)
		size += len(encoded)
	}
	return out
}

// dnsField truncates s to at most limit bytes without splitting a UTF-8 rune.
func dnsField(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// dnsInvalidOutputDiagnostic names the parse failure and includes whichever
// stream can explain it, capped again by result → bounded.
func dnsInvalidOutputDiagnostic(err error, stdout, stderr string) string {
	detail := firstNonEmpty(strings.TrimSpace(stderr), firstLine(stdout), err.Error())
	if detail == "" {
		return "invalid dig output"
	}
	return "invalid dig output: " + detail
}

// dnsUnreachableDiagnostic prefers dig's own error text, then stderr, and
// finally names the target and exit code.
func dnsUnreachableDiagnostic(target string, exitCode int, stdout, stderr string) string {
	if text := strings.TrimSpace(stderr); text != "" {
		return text
	}
	if text := firstLine(stdout); text != "" && !strings.HasPrefix(text, ";") {
		return text
	}
	return fmt.Sprintf("no DNS response from %s (dig exited %d)", target, exitCode)
}

// dnsTimeoutDiagnostic names the time bound that was exceeded, keeping any
// output dig managed to write.
func dnsTimeoutDiagnostic(timeout time.Duration, stderr string) string {
	msg := fmt.Sprintf("dig timed out after %s", timeout)
	if extra := strings.TrimSpace(stderr); extra != "" {
		return msg + ": " + extra
	}
	return msg
}

// isDNSConfigFault reports whether output carries an unusable-option or
// missing-binary diagnostic. The match is textual because dig does not expose
// structured errors; the phrases are specific enough not to match a resolver
// failure.
func isDNSConfigFault(output string) bool {
	msg := strings.ToLower(output)
	if msg == "" {
		return false
	}
	for _, phrase := range []string{
		"invalid option",
		"unusable option",
		"unknown option",
		"option not supported",
		"+yaml is not supported",
		"executable file not found",
		"not found in $path",
		"no such file or directory",
		"no such file",
		// A configured source address that is absent from the host fails when
		// dig binds its socket. It is a configuration fault, not an unreachable
		// server.
		"cannot assign requested address",
		"can't assign requested address",
		"invalid source address",
		"bind: invalid argument",
		"could not bind",
		"couldn't bind",
	} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

// firstLine returns the first non-empty line of s, trimmed.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}
