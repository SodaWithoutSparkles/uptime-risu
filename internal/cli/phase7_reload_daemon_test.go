package cli

// Independent Phase 7 SIGHUP reload verification (tester).
//
// This test drives the *real* risud binary, not the in-process risud() entry
// point: SIGHUP is a process-level signal and the assertions are about a live
// process keeping its last-known-good runtime, so the test builds the binary
// into a temporary directory and talks to it over HTTP and the filesystem.
//
// Scope (D-REL): an applied reload swaps monitors, groups, the credential set
// and the public-status switch and bumps config_generation exactly once; a
// presentation-only reload (a monitor rename) applies without bumping; a
// structurally invalid reload is rejected without touching the runtime; a
// restart-only field (risu.listen) is rejected; and a burst of SIGHUPs yields
// one applied reload, not one per signal.
//
// The generation is read from the live daemon's risu.db through a read-only
// database/sql connection. store.Open is deliberately not used: it migrates
// (writes) and the daemon already owns the database.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite" // the "sqlite" driver, as internal/store uses
)

const (
	// p7ReloadTimeout covers the 500 ms debounce plus process scheduling on a
	// loaded CI host; it is a bound, not a sleep.
	p7ReloadTimeout = 20 * time.Second
)

// p7ConfigSpec is the subset of the schema this test varies. Everything else
// (defaults, HTTP target) stays fixed so a change is unambiguous.
type p7ConfigSpec struct {
	Listen       string
	Target       string
	Token        string
	PublicStatus bool
	Monitors     []string
	GroupMembers []string
	Names        map[string]string
	// Duplicate, when set, appends a second definition of that monitor id,
	// making the document structurally invalid (monitor.duplicate_id).
	Duplicate string
}

// p7RenderConfig renders a complete, valid risu.yaml for spec. Monitor order is
// declaration order; a Name defaults to the id.
func p7RenderConfig(spec p7ConfigSpec) string {
	var b strings.Builder
	fmt.Fprintf(&b, "risu:\n  name: phase7-reload\n  listen: %s\n\n", spec.Listen)
	b.WriteString("defaults:\n  interval: 1h\n  timeout: 2s\n  max_age: 1h\n\n")

	monitor := func(id string) {
		name := spec.Names[id]
		if name == "" {
			name = id
		}
		fmt.Fprintf(&b, "  - id: %s\n    name: %s\n    type: http\n    url: %s\n    allow_private: true\n    expect_status: [200]\n",
			id, name, spec.Target)
	}
	b.WriteString("monitors:\n")
	for _, id := range spec.Monitors {
		monitor(id)
	}
	if spec.Duplicate != "" {
		monitor(spec.Duplicate)
	}

	if len(spec.GroupMembers) > 0 {
		b.WriteString("\ngroups:\n  - id: both\n    policy: all\n    members: [")
		b.WriteString(strings.Join(spec.GroupMembers, ", "))
		b.WriteString("]\n")
	}

	b.WriteString("\naccess:\n")
	fmt.Fprintf(&b, "  public_status: %t\n", spec.PublicStatus)
	b.WriteString("  tokens:\n    - name: admin\n      role: admin\n      token: ")
	b.WriteString(spec.Token)
	b.WriteString("\n")
	return b.String()
}

// p7ModuleRoot walks up from the test's working directory (the package
// directory) to the module root, so `go build ./cmd/risud` resolves the same
// module the test belongs to.
func p7ModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod above the test's working directory")
		}
		dir = parent
	}
}

// p7BuildDaemon builds the real daemon binary into a temporary directory.
func p7BuildDaemon(t *testing.T) string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the go tool is not on PATH: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "risud")
	cmd := exec.Command(goTool, "build", "-o", bin, "./cmd/risud")
	cmd.Dir = p7ModuleRoot(t)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/risud: %v\n%s", err, out)
	}
	return bin
}

// p7FreePort asks the kernel for an unused loopback port and releases it. The
// daemon binds it immediately afterwards; the small race is why the test also
// waits for the daemon's own listening log rather than assuming the bind won.
func p7FreePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a free port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release the reserved port: %v", err)
	}
	return addr
}

type p7Daemon struct {
	cmd    *exec.Cmd
	stderr *syncBuffer
	addr   string
	exited chan struct{}
	waited error
}

// p7StartDaemon runs the binary with the same flags an operator uses and waits
// for the daemon to report the address it bound.
func p7StartDaemon(t *testing.T, bin, cfgPath, dataDir, listen string) *p7Daemon {
	t.Helper()
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	cmd := exec.Command(bin, "-config", cfgPath, "-data", dataDir, "-listen", listen, "-log-level", "debug")
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start risud: %v", err)
	}
	d := &p7Daemon{cmd: cmd, stderr: stderr, exited: make(chan struct{})}
	go func() {
		d.waited = cmd.Wait()
		close(d.exited)
	}()
	t.Cleanup(func() {
		select {
		case <-d.exited:
			return
		default:
		}
		_ = cmd.Process.Signal(syscall.SIGKILL)
		<-d.exited
	})
	d.addr = waitForAddress(t, stderr)
	return d
}

func (d *p7Daemon) hup(t *testing.T) {
	t.Helper()
	if err := d.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}
}

// poll runs cond until it is true or the bound expires. A timeout reports the
// daemon's log, which is usually the fastest way to see why a reload was
// rejected.
func (d *p7Daemon) poll(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s; daemon log:\n%s", timeout, what, d.stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (d *p7Daemon) stop(t *testing.T) {
	t.Helper()
	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	select {
	case <-d.exited:
		if d.waited != nil {
			t.Fatalf("risud did not exit cleanly after SIGTERM: %v; log:\n%s", d.waited, d.stderr.String())
		}
	case <-time.After(10 * time.Second):
		_ = d.cmd.Process.Signal(syscall.SIGKILL)
		<-d.exited
		t.Fatalf("risud did not stop within 10s of SIGTERM; log:\n%s", d.stderr.String())
	}
}

func (d *p7Daemon) alive() bool {
	select {
	case <-d.exited:
		return false
	default:
		return true
	}
}

// p7State is the subset of GET /api/v1/state this test asserts on.
type p7State struct {
	Monitors []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Published bool   `json:"published"`
	} `json:"monitors"`
	Groups []struct {
		ID string `json:"id"`
	} `json:"groups"`
}

// p7HTTPClient bounds every probe so a hung daemon fails the test instead of
// stalling it. Polling closes connections promptly, so no keep-alive tuning is
// needed.
func p7HTTPClient() *http.Client { return &http.Client{Timeout: 3 * time.Second} }

// p7FetchState returns the status code and, when it is 200, the decoded
// snapshot. A transport error is reported as code 0 so pollers simply retry.
func p7FetchState(addr, token string) (int, p7State) {
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/v1/state", nil)
	if err != nil {
		return 0, p7State{}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p7HTTPClient().Do(req)
	if err != nil {
		return 0, p7State{}
	}
	defer resp.Body.Close()
	var doc p7State
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
			return -1, p7State{}
		}
	}
	return resp.StatusCode, doc
}

// p7StatusCode returns the anonymous public status code, or 0 on a transport
// error.
func p7StatusCode(addr string) int {
	resp, err := p7HTTPClient().Get("http://" + addr + "/api/v1/status")
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func p7HasMonitor(doc p7State, id string) bool {
	for _, m := range doc.Monitors {
		if m.ID == id {
			return true
		}
	}
	return false
}

func p7MonitorName(doc p7State, id string) string {
	for _, m := range doc.Monitors {
		if m.ID == id {
			return m.Name
		}
	}
	return ""
}

func p7HasGroup(doc p7State, id string) bool {
	for _, g := range doc.Groups {
		if g.ID == id {
			return true
		}
	}
	return false
}

// p7OpenReadOnly opens the live daemon's database without a migration or a
// write: SQLite's mode=ro makes a stray write fail instead of silently changing
// the file under test.
func p7OpenReadOnly(t *testing.T, path string) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("_busy_timeout", "5000")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatalf("open %s read-only: %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// p7Generation reads the single global config_generation counter (§6.6).
func p7Generation(db *sql.DB) (int64, error) {
	var raw string
	if err := db.QueryRow(`SELECT value FROM metadata WHERE key = 'config_generation'`).Scan(&raw); err != nil {
		return 0, err
	}
	return strconv.ParseInt(raw, 10, 64)
}

func p7MustGeneration(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	gen, err := p7Generation(db)
	if err != nil {
		t.Fatalf("read config_generation: %v", err)
	}
	return gen
}

// TestPhase7DaemonReload is the independent, process-level D-REL verification.
// The phases are intentionally sequential: each one depends on the runtime left
// by the previous one.
func TestPhase7DaemonReload(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	bin := p7BuildDaemon(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "risu.yaml")
	dataDir := filepath.Join(dir, "state")
	listen := p7FreePort(t)
	otherListen := p7FreePort(t)
	if otherListen == listen {
		otherListen = p7FreePort(t)
	}

	write := func(spec p7ConfigSpec) {
		t.Helper()
		if err := os.WriteFile(cfgPath, []byte(p7RenderConfig(spec)), 0o600); err != nil {
			t.Fatalf("write %s: %v", cfgPath, err)
		}
	}

	// --- Phase 0: a known-good baseline -------------------------------------
	initial := p7ConfigSpec{
		Listen:   listen,
		Target:   target.URL,
		Token:    "t1-0123456789abcdef0123456789abc",
		Monitors: []string{"a"},
	}
	write(initial)
	d := p7StartDaemon(t, bin, cfgPath, dataDir, listen)

	d.poll(t, "the daemon to serve /api/v1/state with t1", p7ReloadTimeout, func() bool {
		code, _ := p7FetchState(d.addr, "t1-0123456789abcdef0123456789abc")
		return code == http.StatusOK
	})
	code, doc := p7FetchState(d.addr, "t1-0123456789abcdef0123456789abc")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/state with t1 = %d, want 200", code)
	}
	if !p7HasMonitor(doc, "a") {
		t.Errorf("initial state has no monitor a: %+v", doc.Monitors)
	}
	if p7HasMonitor(doc, "b") {
		t.Errorf("initial state already has monitor b: %+v", doc.Monitors)
	}
	if code := p7StatusCode(d.addr); code != http.StatusNotFound {
		t.Errorf("GET /api/v1/status with public_status false = %d, want 404", code)
	}

	db := p7OpenReadOnly(t, filepath.Join(dataDir, DatabaseFile))
	if gen := p7MustGeneration(t, db); gen != 1 {
		t.Fatalf("boot config_generation = %d, want 1 (a store that has never seen a config starts at 1)", gen)
	}

	// --- Phase 1: an applied reload -----------------------------------------
	// Add monitor b, add a group over both, rotate t1 -> t2 and publish status.
	valid := p7ConfigSpec{
		Listen:       listen,
		Target:       target.URL,
		Token:        "t2-0123456789abcdef0123456789abc",
		PublicStatus: true,
		Monitors:     []string{"a", "b"},
		GroupMembers: []string{"a", "b"},
	}
	write(valid)
	d.hup(t)

	d.poll(t, "the reload to add a+b, the group, t2 and public status with generation 2", p7ReloadTimeout, func() bool {
		code, doc := p7FetchState(d.addr, "t2-0123456789abcdef0123456789abc")
		if code != http.StatusOK || !p7HasMonitor(doc, "a") || !p7HasMonitor(doc, "b") || !p7HasGroup(doc, "both") {
			return false
		}
		gen, err := p7Generation(db)
		return err == nil && gen == 2
	})

	code, doc = p7FetchState(d.addr, "t2-0123456789abcdef0123456789abc")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/state with t2 = %d, want 200 after the reload", code)
	}
	if !p7HasMonitor(doc, "a") || !p7HasMonitor(doc, "b") {
		t.Errorf("state after reload = %+v, want monitors a and b", doc.Monitors)
	}
	if !p7HasGroup(doc, "both") {
		t.Errorf("state after reload = %+v, want group both", doc.Groups)
	}
	if code, _ := p7FetchState(d.addr, "t1-0123456789abcdef0123456789abc"); code != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/state with the rotated-out t1 = %d, want 401", code)
	}
	if code := p7StatusCode(d.addr); code != http.StatusOK {
		t.Errorf("GET /api/v1/status after public_status: true = %d, want 200", code)
	}
	if gen := p7MustGeneration(t, db); gen != 2 {
		t.Fatalf("config_generation after one applied reload = %d, want 2", gen)
	}

	// --- Phase 2: a structurally invalid reload is rejected ------------------
	invalid := valid
	invalid.Monitors = []string{"a", "b", "bogus"}
	invalid.Duplicate = "b" // monitor.duplicate_id
	write(invalid)

	rejectsBefore := strings.Count(d.stderr.String(), "reload rejected: configuration is structurally invalid")
	d.hup(t)
	d.poll(t, "the structurally invalid reload to be rejected", p7ReloadTimeout, func() bool {
		return strings.Count(d.stderr.String(), "reload rejected: configuration is structurally invalid") > rejectsBefore
	})

	code, doc = p7FetchState(d.addr, "t2-0123456789abcdef0123456789abc")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/state after a rejected reload = %d, want 200 (the daemon keeps serving)", code)
	}
	if !p7HasMonitor(doc, "b") {
		t.Errorf("state after a rejected reload = %+v, want monitor b preserved", doc.Monitors)
	}
	if p7HasMonitor(doc, "bogus") {
		t.Errorf("state after a rejected reload = %+v, want the invalid monitor bogus absent", doc.Monitors)
	}
	if !p7HasGroup(doc, "both") {
		t.Errorf("state after a rejected reload = %+v, want group both preserved", doc.Groups)
	}
	if gen := p7MustGeneration(t, db); gen != 2 {
		t.Errorf("config_generation after a rejected reload = %d, want 2 (no bump)", gen)
	}

	// Restore the valid file and prove the reload path accepts it as a no-op:
	// the runtime must not bump the generation for an identical configuration.
	appliedBefore := strings.Count(d.stderr.String(), "configuration reloaded")
	write(valid)
	d.hup(t)
	d.poll(t, "the restored, identical configuration to be accepted as a no-op", p7ReloadTimeout, func() bool {
		return strings.Count(d.stderr.String(), "configuration reloaded") > appliedBefore
	})
	if gen := p7MustGeneration(t, db); gen != 2 {
		t.Errorf("config_generation after a no-op reload = %d, want 2", gen)
	}

	// --- Phase 3: a restart-only field is rejected ---------------------------
	restartOnly := valid
	restartOnly.Listen = otherListen
	write(restartOnly)

	restartRejectsBefore := strings.Count(d.stderr.String(), "reload rejected: restart required")
	d.hup(t)
	d.poll(t, "the risu.listen change to be rejected as restart-required", p7ReloadTimeout, func() bool {
		return strings.Count(d.stderr.String(), "reload rejected: restart required") > restartRejectsBefore
	})

	if code, _ := p7FetchState(d.addr, "t2-0123456789abcdef0123456789abc"); code != http.StatusOK {
		t.Errorf("GET /api/v1/state on the old port after a restart-required reload = %d, want 200", code)
	}
	if !d.alive() {
		t.Fatalf("the daemon exited after a restart-required reload; log:\n%s", d.stderr.String())
	}
	if gen := p7MustGeneration(t, db); gen != 2 {
		t.Errorf("config_generation after a restart-required reload = %d, want 2 (no bump)", gen)
	}

	// --- Phase 4: a presentation-only reload does not bump -------------------
	// A rename is applied so the snapshot shows it, but it changes neither
	// evaluation nor history, so config_generation must stay at 2 (§6.6, D-REL).
	renamed := valid
	renamed.Names = map[string]string{"b": "b-renamed"}
	write(renamed)
	d.hup(t)

	d.poll(t, "the rename of b to apply with generation 2 (presentation only)", p7ReloadTimeout, func() bool {
		code, doc := p7FetchState(d.addr, "t2-0123456789abcdef0123456789abc")
		if code != http.StatusOK || p7MonitorName(doc, "b") != "b-renamed" {
			return false
		}
		gen, err := p7Generation(db)
		return err == nil && gen == 2
	})
	if gen := p7MustGeneration(t, db); gen != 2 {
		t.Errorf("config_generation after a rename = %d, want 2 (presentation only)", gen)
	}

	// --- Phase 5: a SIGHUP burst is debounced to one semantic bump ----------
	// Adding monitor c is semantic; a burst of SIGHUPs must still bump exactly
	// once (a queued duplicate load sees the same fingerprint and is a no-op).
	withC := renamed
	withC.Monitors = []string{"a", "b", "c"}
	write(withC)
	for i := 0; i < 3; i++ {
		d.hup(t)
		time.Sleep(15 * time.Millisecond)
	}

	d.poll(t, "the debounced addition of c to apply with generation 3", p7ReloadTimeout, func() bool {
		code, doc := p7FetchState(d.addr, "t2-0123456789abcdef0123456789abc")
		if code != http.StatusOK || !p7HasMonitor(doc, "c") || p7MonitorName(doc, "b") != "b-renamed" {
			return false
		}
		gen, err := p7Generation(db)
		return err == nil && gen == 3
	})

	if gen := p7MustGeneration(t, db); gen != 3 {
		t.Errorf("config_generation after the debounced reload = %d, want 3 (one bump, not one per SIGHUP)", gen)
	}

	// Cross two debounce windows: a queued duplicate signal may cause one more
	// load, but it is the same fingerprint, so the generation must not move.
	time.Sleep(2*reloadDebounce + 200*time.Millisecond)
	code, doc = p7FetchState(d.addr, "t2-0123456789abcdef0123456789abc")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/state after the debounce windows = %d, want 200", code)
	}
	if got := p7MonitorName(doc, "b"); got != "b-renamed" {
		t.Errorf("monitor b name after the debounce windows = %q, want b-renamed", got)
	}
	if !p7HasMonitor(doc, "c") {
		t.Errorf("state after the debounce windows = %+v, want monitor c", doc.Monitors)
	}
	if gen := p7MustGeneration(t, db); gen != 3 {
		t.Fatalf("config_generation after the debounce windows = %d, want 3 (exactly one bump)", gen)
	}

	// --- Clean shutdown ------------------------------------------------------
	d.stop(t)
	if gen := p7MustGeneration(t, db); gen != 3 {
		t.Errorf("config_generation after a clean shutdown = %d, want 3", gen)
	}
}
