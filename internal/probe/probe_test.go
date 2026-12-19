package probe

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// loadConfig writes yaml to a temporary file and loads it through the real
// loader, so every fixture is a configuration the daemon would accept. The test
// fails rather than probing a configuration that did not load.
func loadConfig(t *testing.T, yaml string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	cfg, diags := config.Load(path, config.Options{})
	if cfg == nil {
		t.Fatalf("configuration did not load: %+v", diags.Errors)
	}
	return cfg
}

// writeExecutable writes a small shell script and makes it executable.
func writeExecutable(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

// closedPort returns a loopback port that was just released, so a connection
// attempt is refused rather than reaching a listener.
func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return port
}

// resultsByName indexes the probed results by monitor id.
func resultsByName(report Report) map[string]MonitorResult {
	out := make(map[string]MonitorResult, len(report.Probed))
	for _, r := range report.Probed {
		out[r.ID] = r
	}
	return out
}

// TestRunProbesEveryEnabledMonitor covers the HTTP, TCP, script, ICMP and DNS
// monitor types against local fixtures and a fake `ping`/`dig` on PATH, and
// confirms a disabled monitor is never probed and never reported (§5.4.5,
// §19.3).
func TestRunProbesEveryEnabledMonitor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	openPort := ln.Addr().(*net.TCPAddr).Port
	refusedPort := closedPort(t)

	dir := t.TempDir()
	script := writeExecutable(t, dir, "ok.sh", "#!/bin/sh\nexit 0\n")

	// A fake `ping` earlier on PATH: the ICMP check shells out to `ping` (§5.2)
	// and the test must not depend on the host's binary or privileges.
	pingDir := t.TempDir()
	writeExecutable(t, pingDir, "ping",
		"#!/bin/sh\necho \"1 packets transmitted, 1 packets received, 0% packet loss\"\nexit 0\n")
	// A fake `dig` emits the +yaml message the DNS checker parses, so the test
	// never contacts a resolver (§5.2).
	writeExecutable(t, pingDir, "dig", `#!/bin/sh
cat <<'RISU_DIG'
- type: MESSAGE
  message:
    socket_protocol: UDP
    response_address: "127.0.0.1"
    response_message_data:
      status: NOERROR
      flags: qr rd ra
      ANSWER: 1
      ANSWER_SECTION:
        - 'example.com. 300 IN A 93.184.216.34'
RISU_DIG
exit 0
`)
	t.Setenv("PATH", pingDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := loadConfig(t, fmt.Sprintf(`
risu:
  concurrency: 4
defaults:
  timeout: 5s
monitors:
  - id: http-ok
    type: http
    url: %[1]s/ok
    allow_private: true
  - id: http-bad
    type: http
    url: %[1]s/bad
    allow_private: true
  - id: tcp-ok
    type: tcp
    target: 127.0.0.1
    allow_private: true
    port: %[2]d
  - id: tcp-down
    type: tcp
    target: 127.0.0.1
    allow_private: true
    port: %[3]d
  - id: script-ok
    type: script
    command: %[4]s
  - id: icmp-ok
    type: icmp
    target: 127.0.0.1
    allow_private: true
    count: 1
  - id: dns-ok
    type: dns
    target: example.com
    rich_metadata: dns
  - id: disabled-mon
    type: http
    url: %[1]s/ok
    allow_private: true
    enabled: false
`, server.URL, openPort, refusedPort, script))

	report := Run(context.Background(), cfg, Options{Concurrency: 4})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	if report.TotalMonitors != 8 {
		t.Errorf("TotalMonitors = %d, want 8", report.TotalMonitors)
	}
	if len(report.Probed) != 7 {
		t.Fatalf("probed %d monitors, want 7 (the disabled one is never probed): %+v", len(report.Probed), report.Probed)
	}

	got := resultsByName(report)
	want := map[string]struct {
		state model.State
		class model.ResultClass
	}{
		"http-ok":   {model.StateUp, model.ResultOK},
		"http-bad":  {model.StateDown, model.ResultAssertionFailed},
		"tcp-ok":    {model.StateUp, model.ResultOK},
		"tcp-down":  {model.StateDown, model.ResultUnreachable},
		"script-ok": {model.StateUp, model.ResultOK},
		"icmp-ok":   {model.StateUp, model.ResultOK},
		"dns-ok":    {model.StateUp, model.ResultOK},
	}
	for id, want := range want {
		r, ok := got[id]
		if !ok {
			t.Errorf("monitor %q was not probed", id)
			continue
		}
		if r.State != want.state || r.Class != want.class {
			t.Errorf("%s: state/class = %s/%s, want %s/%s (detail %q)", id, r.State, r.Class, want.state, want.class, r.Detail)
		}
		if !r.Probed {
			t.Errorf("%s: Probed = false, want true", id)
		}
		if r.Metadata == nil {
			t.Errorf("%s: Metadata is nil, want a non-nil map", id)
		}
	}
	if _, ok := got["disabled-mon"]; ok {
		t.Error("disabled-mon was probed; a disabled monitor is never probed (§5.4.5)")
	}
	if down := got["http-bad"].Detail; down == "" {
		t.Error("http-bad: Detail is empty, want the assertion diagnostic")
	}
	// §5.5: rich_metadata: dns surfaces the parsed dig fields on the probe
	// result, so `risu probe` can show them.
	if md := got["dns-ok"].Metadata; md["dns_status"] != "NOERROR" {
		t.Errorf("dns-ok metadata = %v, want dns_status NOERROR", md)
	}
}

// TestRunOnlySelection: --only is a path.Match glob over IDs; every selected
// monitor still runs once and nothing else does.
func TestRunOnlySelection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := loadConfig(t, fmt.Sprintf(`
monitors:
  - id: db-a
    type: http
    url: %[1]s/a
    allow_private: true
  - id: db-b
    type: http
    url: %[1]s/b
    allow_private: true
  - id: api
    type: http
    url: %[1]s/api
    allow_private: true
`, server.URL))

	report := Run(context.Background(), cfg, Options{Only: "db-*"})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	if report.TotalMonitors != 3 {
		t.Errorf("TotalMonitors = %d, want 3 (the whole configuration)", report.TotalMonitors)
	}
	if len(report.Probed) != 2 {
		t.Fatalf("probed %d monitors, want 2: %+v", len(report.Probed), report.Probed)
	}
	for _, r := range report.Probed {
		if !strings.HasPrefix(r.ID, "db-") {
			t.Errorf("probed %q, which does not match db-*", r.ID)
		}
	}
}

// TestRunSkipsPushMonitors: a push monitor has no active probe, so a bulk run
// never selects it and never reports the fake config_error that execute's
// default branch would produce for it (§5.2, §19.3).
func TestRunSkipsPushMonitors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := loadConfig(t, fmt.Sprintf(`
defaults:
  interval: 30s
monitors:
  - id: web
    type: http
    url: %[1]s/ok
    allow_private: true
  - id: beat
    type: push
    push:
      token: push-heartbeat-token-0123456789abcdef
`, server.URL))

	report := Run(context.Background(), cfg, Options{})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	if report.TotalMonitors != 2 {
		t.Errorf("TotalMonitors = %d, want 2", report.TotalMonitors)
	}
	if len(report.Probed) != 1 {
		t.Fatalf("probed %d monitors, want 1 (only the http one has a check): %+v", len(report.Probed), report.Probed)
	}
	got := report.Probed[0]
	if got.ID != "web" || got.State != model.StateUp || got.Class != model.ResultOK {
		t.Errorf("probed %q state/class = %s/%s, want web UP/ok", got.ID, got.State, got.Class)
	}
	if _, ok := resultsByName(report)["beat"]; ok {
		t.Error("beat was probed; a push monitor has no check to run (§5.2)")
	}
}

// TestRunOnlyPushMonitorIsAnError: --only selecting a push monitor and nothing
// else is a usage error naming the ingest endpoint, not an empty report that
// looks like a broken glob.
func TestRunOnlyPushMonitorIsAnError(t *testing.T) {
	cfg := loadConfig(t, `
defaults:
  interval: 30s
monitors:
  - id: beat
    type: push
    push:
      token: push-heartbeat-token-0123456789abcdef
`)

	report := Run(context.Background(), cfg, Options{Only: "beat"})
	if report.Err == nil {
		t.Fatal("Err = nil, want a usage error for a selection with no check to probe")
	}
	msg := report.Err.Error()
	if !strings.Contains(msg, `"beat"`) {
		t.Errorf("Err = %q, want it to name the monitor (%q)", msg, "beat")
	}
	if !strings.Contains(msg, "/api/v1/push/beat") {
		t.Errorf("Err = %q, want it to name the ingest path %q", msg, "/api/v1/push/beat")
	}
	if len(report.Probed) != 0 {
		t.Errorf("probed %d monitors, want none", len(report.Probed))
	}
}

// TestRunMixedOnlySelection: --only matching both monitor kinds probes the
// monitors with checks and succeeds, because the selection is not push-only.
func TestRunMixedOnlySelection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := loadConfig(t, fmt.Sprintf(`
defaults:
  interval: 30s
monitors:
  - id: web
    type: http
    url: %[1]s/ok
    allow_private: true
  - id: beat
    type: push
    push:
      token: push-heartbeat-token-0123456789abcdef
`, server.URL))

	report := Run(context.Background(), cfg, Options{Only: "*"})
	if report.Err != nil {
		t.Fatalf("Run: %v (a mixed selection has something to probe)", report.Err)
	}
	if len(report.Probed) != 1 || report.Probed[0].ID != "web" {
		t.Fatalf("Probed = %+v, want only web", report.Probed)
	}
	if report.Probed[0].State != model.StateUp {
		t.Errorf("web state = %s, want UP (%s)", report.Probed[0].State, report.Probed[0].Detail)
	}
}

// TestRunMalformedPattern: a pattern path.Match rejects is surfaced through
// Report.Err instead of silently selecting nothing (§19.3, cli.md usage error).
func TestRunMalformedPattern(t *testing.T) {
	cfg := loadConfig(t, `
monitors:
  - id: api
    type: http
    url: http://127.0.0.1:1/
`)
	report := Run(context.Background(), cfg, Options{Only: "["})
	if report.Err == nil {
		t.Fatal("Err = nil, want a usage error for the malformed pattern")
	}
	if len(report.Probed) != 0 {
		t.Errorf("probed %d monitors, want none", len(report.Probed))
	}
}

// TestRunNoGroups: --no-groups skips evaluation, so Groups stays empty even
// when the configuration declares one.
func TestRunNoGroups(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := loadConfig(t, fmt.Sprintf(`
monitors:
  - id: a
    type: http
    url: %[1]s/a
    allow_private: true
  - id: b
    type: http
    url: %[1]s/b
    allow_private: true
groups:
  - id: pair
    policy: all
    members: [a, b]
`, server.URL))

	report := Run(context.Background(), cfg, Options{NoGroups: true})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	if len(report.Groups) != 0 {
		t.Errorf("Groups = %+v, want empty under --no-groups", report.Groups)
	}
}

// TestRunEvaluatesGroups: groups are evaluated from the raw results, a disabled
// child is EXCLUDED and not counted, and a group declared before its child group
// still sees the child's evaluated state (dependency order).
func TestRunEvaluatesGroups(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := loadConfig(t, fmt.Sprintf(`
monitors:
  - id: a
    type: http
    url: %[1]s/ok
    allow_private: true
  - id: b
    type: http
    url: %[1]s/bad
    allow_private: true
  - id: c
    type: http
    url: %[1]s/ok
    allow_private: true
    enabled: false
groups:
  # Declared first on purpose: it names any-group, declared below, so the
  # evaluator must order children before parents.
  - id: parent
    policy: all
    members: [any-group]
  - id: any-group
    policy: any
    members: [a, b, c]
  - id: all-group
    policy: all
    members: [a, b]
`, server.URL))

	report := Run(context.Background(), cfg, Options{})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	if len(report.Groups) != 3 {
		t.Fatalf("got %d groups, want 3: %+v", len(report.Groups), report.Groups)
	}

	byID := make(map[string]GroupResult, len(report.Groups))
	for _, g := range report.Groups {
		byID[g.ID] = g
	}

	// ANY(UP, DOWN, EXCLUDED): n == 2, u == 1, d == 1, and the derived floor of
	// 1 makes one available child DEGRADED (§6.2, §6.2.1).
	anyGroup := byID["any-group"]
	if anyGroup.State != model.StateDegraded {
		t.Errorf("any-group state = %s, want DEGRADED", anyGroup.State)
	}
	if anyGroup.Up != 1 || anyGroup.Down != 1 || anyGroup.Excluded != 1 {
		t.Errorf("any-group counts u/g/d/x/Excluded = %d/%d/%d/%d/%d, want 1/0/1/0/1",
			anyGroup.Up, anyGroup.Degraded, anyGroup.Down, anyGroup.Unknown, anyGroup.Excluded)
	}
	if anyGroup.Quorum != 2 {
		t.Errorf("any-group quorum = %d, want 2 (the enabled child count)", anyGroup.Quorum)
	}
	if anyGroup.Floor != config.DefaultDegradedFloor {
		t.Errorf("any-group floor = %d, want %d", anyGroup.Floor, config.DefaultDegradedFloor)
	}
	if got := strings.Join(anyGroup.Children, ","); got != "a,b,c" {
		t.Errorf("any-group children = %q, want %q", got, "a,b,c")
	}

	// ALL(UP, DOWN) is DOWN; an EXCLUDED child is not counted anywhere.
	allGroup := byID["all-group"]
	if allGroup.State != model.StateDown {
		t.Errorf("all-group state = %s, want DOWN", allGroup.State)
	}
	if allGroup.Up != 1 || allGroup.Down != 1 || allGroup.Excluded != 0 {
		t.Errorf("all-group counts = %d UP, %d DOWN, %d excluded, want 1/1/0", allGroup.Up, allGroup.Down, allGroup.Excluded)
	}

	// A DEGRADED child counts as available to an ALL parent (§6.3), so the
	// parent is UP — and it is UP only if the child group was evaluated first.
	parent := byID["parent"]
	if parent.State != model.StateUp {
		t.Errorf("parent state = %s, want UP (a DEGRADED child is available)", parent.State)
	}
	if parent.Degraded != 1 {
		t.Errorf("parent degraded children = %d, want 1", parent.Degraded)
	}
}

// TestRunGroupsSeeUnprobedAsUnknown: a monitor excluded by --only is an UNKNOWN
// child, never EXCLUDED — it is enabled, it simply was not observed (§6.3).
func TestRunGroupsSeeUnprobedAsUnknown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := loadConfig(t, fmt.Sprintf(`
monitors:
  - id: a
    type: http
    url: %[1]s/a
    allow_private: true
  - id: b
    type: http
    url: %[1]s/b
    allow_private: true
groups:
  - id: pair
    policy: all
    members: [a, b]
`, server.URL))

	report := Run(context.Background(), cfg, Options{Only: "a"})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	if len(report.Groups) != 1 {
		t.Fatalf("got %d groups, want 1", len(report.Groups))
	}
	g := report.Groups[0]
	if g.Up != 1 || g.Unknown != 1 || g.Excluded != 0 {
		t.Errorf("counts u/x/excluded = %d/%d/%d, want 1/1/0", g.Up, g.Unknown, g.Excluded)
	}
	if g.State != model.StateUnknown {
		t.Errorf("pair state = %s, want UNKNOWN (an ALL group with an unobserved child)", g.State)
	}
}

// TestRunTimeoutOverride: a positive Options.Timeout replaces every monitor's
// configured timeout (cli.md's --timeout).
// TestRunUnixSocketTCPMonitor probes a socket-mode tcp monitor through the real
// loader and checker: a live unix listener makes the monitor UP with class ok,
// and an absent socket makes it DOWN with class unreachable.
func TestRunUnixSocketTCPMonitor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	cfg := loadConfig(t, fmt.Sprintf(`
defaults:
  timeout: 5s
monitors:
  - id: socket-ok
    type: tcp
    socket: %[1]s
  - id: socket-down
    type: tcp
    socket: %[2]s
`, path, filepath.Join(dir, "absent.sock")))

	report := Run(context.Background(), cfg, Options{Concurrency: 2})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	got := resultsByName(report)
	if r := got["socket-ok"]; r.State != model.StateUp || r.Class != model.ResultOK {
		t.Errorf("socket-ok: state/class = %s/%s, want UP/ok (detail %q)", r.State, r.Class, r.Detail)
	}
	if r := got["socket-down"]; r.State != model.StateDown || r.Class != model.ResultUnreachable {
		t.Errorf("socket-down: state/class = %s/%s, want DOWN/unreachable (detail %q)", r.State, r.Class, r.Detail)
	}
}

func TestRunTimeoutOverride(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	defer close(release)

	cfg := loadConfig(t, fmt.Sprintf(`
defaults:
  timeout: 30s
monitors:
  - id: slow
    type: http
    url: %[1]s/
    allow_private: true
`, server.URL))

	report := Run(context.Background(), cfg, Options{Timeout: 50 * time.Millisecond})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	if len(report.Probed) != 1 {
		t.Fatalf("probed %d monitors, want 1", len(report.Probed))
	}
	if got := report.Probed[0]; got.State != model.StateDown || got.Class != model.ResultTimeout {
		t.Errorf("state/class = %s/%s, want DOWN/timeout (the 50ms override beat the 30s configured timeout)",
			got.State, got.Class)
	}
}

// TestRunConcurrencyBound: the limiter admits at most Options.Concurrency
// checks at once. The httptest handler records the peak number of requests it
// serves simultaneously, which is the bound made observable without timing
// assertions.
func TestRunConcurrencyBound(t *testing.T) {
	var current, peak int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&current, 1)
		for {
			old := atomic.LoadInt64(&peak)
			if n <= old || atomic.CompareAndSwapInt64(&peak, old, n) {
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
		atomic.AddInt64(&current, -1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	var monitors strings.Builder
	for i := 0; i < 6; i++ {
		fmt.Fprintf(&monitors, "  - id: m-%d\n    type: http\n    url: %s/%d\n    allow_private: true\n", i, server.URL, i)
	}
	cfg := loadConfig(t, "monitors:\n"+monitors.String())

	report := Run(context.Background(), cfg, Options{Concurrency: 2})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	if len(report.Probed) != 6 {
		t.Fatalf("probed %d monitors, want 6", len(report.Probed))
	}
	for _, r := range report.Probed {
		if r.State != model.StateUp {
			t.Errorf("%s state = %s, want UP (%s)", r.ID, r.State, r.Detail)
		}
	}
	if got := atomic.LoadInt64(&peak); got > 2 {
		t.Errorf("peak concurrent checks = %d, want at most the configured 2", got)
	} else if got < 2 {
		t.Errorf("peak concurrent checks = %d, want the bound to be reached (2)", got)
	}
}

// TestProbePackageHasNoSideEffectDependencies is the D20 structural assertion:
// internal/probe must never import store, bus, notify or engine, so no probe run
// can open the database, publish an event or construct a notifier.
func TestProbePackageHasNoSideEffectDependencies(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("go toolchain not on PATH: %v", err)
	}
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps .: %v", err)
	}
	for _, forbidden := range []string{
		"github.com/sodawithoutsparkles/uptime-risu/internal/store",
		"github.com/sodawithoutsparkles/uptime-risu/internal/bus",
		"github.com/sodawithoutsparkles/uptime-risu/internal/notify",
		"github.com/sodawithoutsparkles/uptime-risu/internal/engine",
	} {
		if strings.Contains(string(out), forbidden) {
			t.Errorf("internal/probe depends on %s; a probe run must have no database, bus, notifier or engine (§19.3, D20)", forbidden)
		}
	}
	// The dependency list is also a positive check: the probe package is built
	// from the pure pieces, so a silent removal of the guarantee is visible.
	for _, want := range []string{
		"github.com/sodawithoutsparkles/uptime-risu/internal/check",
		"github.com/sodawithoutsparkles/uptime-risu/internal/eval",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("internal/probe does not depend on %s; the probe no longer runs real checks or evaluation", want)
		}
	}
}

// TestRunNilConfig: a nil configuration is a reported error, never a panic.
func TestRunNilConfig(t *testing.T) {
	report := Run(context.Background(), nil, Options{})
	if report.Err == nil {
		t.Fatal("Err = nil, want an error for a nil configuration")
	}
	if len(report.Probed) != 0 || len(report.Groups) != 0 {
		t.Errorf("probed/groups = %d/%d, want none", len(report.Probed), len(report.Groups))
	}
}
