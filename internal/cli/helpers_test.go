package cli

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// harness captures one invocation's streams and fixes its outside world: no
// environment variables, a working directory holding no configuration, and
// whatever files a test declares. Commands are called through the same
// functions the entrypoints call, so the tests exercise the real paths —
// discovery, the shared loader, the renderers and the exit codes — rather than
// a re-implementation of them.
type harness struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	env    env

	dir    string
	values map[string]string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{dir: t.TempDir(), values: map[string]string{}}
	h.env = env{
		stdout: &h.stdout,
		stderr: &h.stderr,
		getenv: func(key string) string { return h.values[key] },
		getwd:  func() (string, error) { return h.dir, nil },
		stat:   os.Stat,
	}
	return h
}

// setenv sets a variable for this invocation only; the real environment is
// never read, so a machine's $RISU_CONFIG cannot change a test's outcome.
func (h *harness) setenv(key, value string) { h.values[key] = value }

func (h *harness) stdoutText() string { return h.stdout.String() }
func (h *harness) stderrText() string { return h.stderr.String() }

// lines returns stdout's non-empty lines.
func (h *harness) lines() []string {
	var out []string
	for _, line := range strings.Split(h.stdoutText(), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// firstLine is the summary line cli.md puts first in the text output.
func (h *harness) firstLine(t *testing.T) string {
	t.Helper()
	lines := h.lines()
	if len(lines) == 0 {
		t.Fatalf("no output; stderr: %q", h.stderrText())
	}
	return lines[0]
}

// fixture is the path of one of this package's testdata configurations.
func fixture(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("testdata", name)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return path
}

// wantExit fails the test unless code is the exit code cli.md prescribes.
func wantExit(t *testing.T, got, want int, h *harness) {
	t.Helper()
	if got != want {
		t.Errorf("exit code = %d, want %d; stdout=%q stderr=%q", got, want, h.stdoutText(), h.stderrText())
	}
}

// wantConfigFailure asserts that a command stopped because a configuration file
// was found but could not be loaded: stderr is exactly the load diagnostic,
// naming path, and no database-path message appears. The exit code is the
// caller's to check.
func wantConfigFailure(t *testing.T, h *harness, path string) {
	t.Helper()
	stderr := h.stderrText()
	prefix := "risu: load configuration " + path + ": "
	if !strings.HasPrefix(stderr, prefix) {
		t.Errorf("stderr = %q, want it to lead with %q", stderr, prefix)
	} else if detail := strings.TrimSpace(strings.TrimPrefix(stderr, prefix)); detail == "" {
		t.Errorf("stderr = %q, want a diagnostic after %q", stderr, prefix)
	}
	if strings.Contains(stderr, "no database at") {
		t.Errorf("stderr = %q, want no database-path message: the command must stop at the configuration", stderr)
	}
	if got := h.stdoutText(); got != "" {
		t.Errorf("stdout = %q, want nothing", got)
	}
}

// objectKeys returns a JSON object's top-level keys, sorted, so a test can
// assert a document's exact shape instead of only the fields it reads.
func objectKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode JSON object: %v; raw=%s", err, raw)
	}
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// testFileInfo is a minimal os.FileInfo; dir selects directory-ness.
type testFileInfo struct{ dir bool }

func (f testFileInfo) Name() string       { return "risu.yaml" }
func (f testFileInfo) Size() int64        { return 0 }
func (f testFileInfo) Mode() fs.FileMode  { return 0 }
func (f testFileInfo) ModTime() time.Time { return time.Time{} }
func (f testFileInfo) IsDir() bool        { return f.dir }
func (f testFileInfo) Sys() any           { return nil }

// existsOnly returns a stat function that reports exactly the named paths as
// existing regular files. Discovery is then tested against the documented
// order — including the /etc candidate — without depending on the host.
func existsOnly(paths ...string) func(string) (os.FileInfo, error) {
	exists := make(map[string]bool, len(paths))
	for _, path := range paths {
		exists[path] = true
	}
	return func(name string) (os.FileInfo, error) {
		if exists[name] {
			return testFileInfo{}, nil
		}
		return nil, fs.ErrNotExist
	}
}
