package cli

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDiscoverConfigOrder covers cli.md's discovery order, first match wins:
// --config PATH, $RISU_CONFIG, $PWD/risu.yaml, $PWD/risu.yml,
// /etc/risu/risu.yaml. The filesystem is supplied by the test, so the order is
// asserted without depending on the host's /etc.
func TestDiscoverConfigOrder(t *testing.T) {
	const (
		cwd      = "/work"
		flagPath = "/flag.yaml"
		envPath  = "/env.yaml"
	)

	cases := []struct {
		name     string
		explicit string
		env      string
		existing []string
		want     string
	}{
		{
			name:     "--config beats $RISU_CONFIG and the working directory",
			explicit: flagPath,
			env:      envPath,
			existing: []string{filepath.Join(cwd, "risu.yaml"), etcConfig},
			want:     flagPath,
		},
		{
			name:     "$RISU_CONFIG beats the working directory",
			env:      envPath,
			existing: []string{filepath.Join(cwd, "risu.yaml"), etcConfig},
			want:     envPath,
		},
		{
			name:     "$PWD/risu.yaml beats $PWD/risu.yml",
			existing: []string{filepath.Join(cwd, "risu.yaml"), filepath.Join(cwd, "risu.yml"), etcConfig},
			want:     filepath.Join(cwd, "risu.yaml"),
		},
		{
			name:     "$PWD/risu.yml matches when there is no $PWD/risu.yaml",
			existing: []string{filepath.Join(cwd, "risu.yml"), etcConfig},
			want:     filepath.Join(cwd, "risu.yml"),
		},
		{
			name:     "/etc/risu/risu.yaml is the last candidate",
			existing: []string{etcConfig},
			want:     etcConfig,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.dir = cwd
			if tc.env != "" {
				h.setenv("RISU_CONFIG", tc.env)
			}
			h.env.stat = existsOnly(tc.existing...)

			got, err := h.env.discoverConfig(tc.explicit)
			if err != nil {
				t.Fatalf("discoverConfig: %v", err)
			}
			if got != tc.want {
				t.Errorf("discoverConfig = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDiscoverConfigNotFoundNamesTheSearchOrder: "no configuration found" is
// only actionable next to the list that was searched (cli.md).
func TestDiscoverConfigNotFoundNamesTheSearchOrder(t *testing.T) {
	h := newHarness(t)
	h.dir = "/work"
	h.env.stat = existsOnly() // nothing exists, including /etc/risu/risu.yaml

	path, err := h.env.discoverConfig("")
	if err == nil {
		t.Fatalf("discoverConfig = %q, want an error", path)
	}
	for _, candidate := range []string{"--config PATH", "$RISU_CONFIG", "$PWD/risu.yaml", "$PWD/risu.yml", etcConfig} {
		if !strings.Contains(err.Error(), candidate) {
			t.Errorf("error %q does not name the candidate %q", err, candidate)
		}
	}
}

// TestDiscoverConfigExplicitPathIsHonouredAsGiven: an explicit path that does
// not exist is reported by the loader, not silently replaced by some other
// configuration (§4.2).
func TestDiscoverConfigExplicitPathIsHonouredAsGiven(t *testing.T) {
	h := newHarness(t)
	h.setenv("RISU_CONFIG", "/env.yaml")
	h.env.stat = existsOnly("/etc/risu/risu.yaml")

	got, err := h.env.discoverConfig("/missing.yaml")
	if err != nil {
		t.Fatalf("discoverConfig: %v", err)
	}
	if got != "/missing.yaml" {
		t.Errorf("discoverConfig = %q, want %q", got, "/missing.yaml")
	}
}

// TestDiscoverConfigIgnoresDirectories: the ambient candidates are file names
// (cli.md), so a directory of that name is not a match; --config may still name
// a configuration directory, which the loader accepts (§2.3).
func TestDiscoverConfigIgnoresDirectories(t *testing.T) {
	h := newHarness(t)
	h.dir = "/work"
	h.env.stat = func(name string) (os.FileInfo, error) {
		switch name {
		case filepath.Join(h.dir, "risu.yaml"):
			return testFileInfo{dir: true}, nil // a directory, not a configuration file
		case filepath.Join(h.dir, "risu.yml"):
			return testFileInfo{}, nil
		}
		return nil, fs.ErrNotExist
	}

	got, err := h.env.discoverConfig("")
	if err != nil {
		t.Fatalf("discoverConfig: %v", err)
	}
	if want := filepath.Join(h.dir, "risu.yml"); got != want {
		t.Errorf("discoverConfig = %q, want %q", got, want)
	}
}

// TestDiscoverConfigSurvivesAnUnresolvableWorkingDirectory: a working directory
// that cannot be read contributes no candidates; the remaining ones still apply.
func TestDiscoverConfigSurvivesAnUnresolvableWorkingDirectory(t *testing.T) {
	h := newHarness(t)
	h.env.getwd = func() (string, error) { return "", fs.ErrNotExist }
	h.env.stat = existsOnly(etcConfig)

	got, err := h.env.discoverConfig("")
	if err != nil {
		t.Fatalf("discoverConfig: %v", err)
	}
	if got != etcConfig {
		t.Errorf("discoverConfig = %q, want %q", got, etcConfig)
	}
}

// TestDataDirPrecedence covers cli.md: --data, then $RISU_DATA, then
// /var/lib/risu.
func TestDataDirPrecedence(t *testing.T) {
	if DefaultDataDir != "/var/lib/risu" {
		t.Errorf("DefaultDataDir = %q, want %q (cli.md)", DefaultDataDir, "/var/lib/risu")
	}

	h := newHarness(t)
	if got := h.env.dataDir("/srv/flag"); got != "/srv/flag" {
		t.Errorf("--data: dataDir = %q, want %q", got, "/srv/flag")
	}
	h.setenv("RISU_DATA", "/srv/env")
	if got := h.env.dataDir(""); got != "/srv/env" {
		t.Errorf("$RISU_DATA: dataDir = %q, want %q", got, "/srv/env")
	}
	if got := h.env.dataDir("/srv/flag"); got != "/srv/flag" {
		t.Errorf("--data over $RISU_DATA: dataDir = %q, want %q", got, "/srv/flag")
	}
	delete(h.values, "RISU_DATA")
	if got := h.env.dataDir(""); got != DefaultDataDir {
		t.Errorf("default: dataDir = %q, want %q", got, DefaultDataDir)
	}
}
