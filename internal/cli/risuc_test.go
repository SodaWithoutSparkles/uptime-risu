package cli

import (
	"strings"
	"testing"
)

// TestRisucNoAdministrativeCommand: risuc carries the read-only subset and
// nothing else (D18, §19.5). Every administrative command the shared tree has
// is an unknown command here — a usage error, never a silent stub or a
// pass-through to risu.
func TestRisucNoAdministrativeCommand(t *testing.T) {
	for _, command := range []string{"incidents", "silence", "probe", "backup", "config"} {
		t.Run(command, func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risuc(h.env, []string{command}), ExitUsage, h)
			if !strings.Contains(h.stderrText(), "unknown command") {
				t.Errorf("stderr = %q, want an unknown-command message", h.stderrText())
			}
			if got := h.stdoutText(); got != "" {
				t.Errorf("stdout = %q, want nothing", got)
			}
		})
	}
}

// TestRisucNoInventedCommands: an unknown command and a missing command are
// usage errors (cli.md exit 2), not silent stubs.
func TestRisucNoInventedCommands(t *testing.T) {
	for _, args := range [][]string{{}, {"summaryx"}, {"frobnicate"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risuc(h.env, args), ExitUsage, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want a usage message")
			}
		})
	}
}
