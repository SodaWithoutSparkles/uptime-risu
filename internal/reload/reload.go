// Package reload drives SIGHUP configuration reloads for the daemon (§4.2).
//
// The supervisor owns the reload *policy*: debouncing a burst of signals,
// loading through the one shared loader (D19) and rejecting a configuration
// that cannot be applied without a restart. It does not install signal
// handlers — signal.Notify belongs to the caller, so tests can drive Run with
// a plain channel — and it does not know how the runtime is rebuilt: an
// Applier performs the atomic swap and guarantees that a failed Apply leaves
// the previous configuration running.
package reload

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// diagnosticLimit bounds how many diagnostics one rejected reload logs. A
// broken configuration can report the same mistake on every monitor, and the
// operator needs the first few distinct findings, not a megabyte of log.
const diagnosticLimit = 10

// Applier applies one already-validated configuration atomically.
type Applier interface {
	Apply(ctx context.Context, cfg *config.Config) error
	Current() *config.Config // last successfully applied config; nil before the first
}

// Supervisor turns a stream of reload signals into debounced reload attempts.
//
// A Supervisor is not safe for concurrent use: Run must be called at most once,
// and the Applier it holds is only called from that goroutine.
type Supervisor struct {
	path     string
	debounce time.Duration
	applier  Applier
	log      *slog.Logger
}

// New returns a Supervisor that reloads path. A non-positive debounce applies
// immediately on the first signal. A nil log discards output; a nil applier is
// a programming error and panics.
func New(path string, debounce time.Duration, app Applier, log *slog.Logger) *Supervisor {
	if app == nil {
		panic("reload: nil applier")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Supervisor{path: path, debounce: debounce, applier: app, log: log}
}

// Run processes reload signals until ctx is canceled.
//
// The first signal opens a debounce window; further signals that arrive before
// the window closes are absorbed, so a burst produces exactly one load. Signals
// still queued when the timer fires — or that land while the configuration is
// being loaded — are absorbed too, so they cannot start a second load for the
// same burst. A signal that arrives while the resulting Apply is running stays
// queued, is read after it completes, and opens exactly one more window, since
// it may describe a newer configuration. A nil hup means no signal source:
// Run then only waits for ctx.
func (s *Supervisor) Run(ctx context.Context, hup <-chan os.Signal) {
	if hup == nil {
		<-ctx.Done()
		return
	}

	var timer *time.Timer
	var due <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-hup:
			if due != nil {
				// The window is already open: absorb this signal rather than
				// resetting the timer, so a burst yields one load (D-REL).
				continue
			}
			if s.debounce <= 0 {
				s.reload(ctx, nil)
				continue
			}
			timer = time.NewTimer(s.debounce)
			due = timer.C
		case <-due:
			timer = nil
			due = nil
			// The timer and a queued signal can both be ready in the same
			// select, and select may pick the timer: a signal that arrived
			// inside the window would then still be buffered. Absorb those
			// before applying, so one burst yields one load. A signal that
			// arrives later — during Apply — opens the next window, which is
			// correct because it may describe a newer configuration.
			drainSignals(hup)
			s.reload(ctx, hup)
		}
	}
}

// drainSignals consumes every signal already buffered on hup, without blocking.
func drainSignals(hup <-chan os.Signal) {
	for {
		select {
		case <-hup:
		default:
			return
		}
	}
}

// reload makes one attempt: load, reject structural errors and restart-only
// changes, otherwise hand the configuration to the applier. The last-known-good
// configuration keeps running on every rejected path.
//
// hup is drained once more immediately before Apply: a signal can land while
// the configuration is being loaded (after the debounce window closed but
// before anything was applied), and that one still belongs to the burst that is
// about to be applied. Signals that arrive during Apply itself stay queued and
// open the next window, because they may describe a newer configuration.
func (s *Supervisor) reload(ctx context.Context, hup <-chan os.Signal) {
	cfg, diags := config.Load(s.path, config.Options{})
	if cfg == nil || len(diags.Errors) > 0 {
		s.logDiagnostics(diags)
		return
	}

	if changes := NonReloadableChanges(s.applier.Current(), cfg); len(changes) > 0 {
		s.log.Warn("reload rejected: restart required: " + strings.Join(changes, ", "))
		return
	}

	drainSignals(hup)
	if err := s.applier.Apply(ctx, cfg); err != nil {
		// The applier guarantees the failed attempt left the runtime untouched,
		// so the supervisor only reports it and keeps serving the old config.
		s.log.Error("configuration reload failed", "error", err)
		return
	}

	s.log.Info("configuration reloaded",
		"files", len(cfg.Files),
		"monitors", len(cfg.Monitors),
		"groups", len(cfg.Groups))
}

// logDiagnostics reports why a configuration was rejected. It names the count
// of findings and logs a bounded prefix of them with their location, which is
// what lets an operator fix the file without reading the whole daemon log.
func (s *Supervisor) logDiagnostics(diags config.Diagnostics) {
	s.log.Error("reload rejected: configuration is structurally invalid",
		"errors", len(diags.Errors),
		"warnings", len(diags.Warnings))

	for i, d := range diags.Errors {
		if i == diagnosticLimit {
			s.log.Error("configuration error",
				"more", len(diags.Errors)-diagnosticLimit)
			break
		}
		s.log.Error("configuration error",
			"id", d.ID,
			"path", d.Path,
			"message", d.Message,
			"file", d.File,
			"line", d.Line)
	}

	// Warnings do not reject a configuration (§4.2), but they are part of the
	// load result and an operator who just reloaded should see them.
	for i, d := range diags.Warnings {
		if i == diagnosticLimit {
			s.log.Warn("configuration warning",
				"more", len(diags.Warnings)-diagnosticLimit)
			break
		}
		s.log.Warn("configuration warning",
			"id", d.ID,
			"path", d.Path,
			"message", d.Message,
			"file", d.File,
			"line", d.Line)
	}
}

// NonReloadableChanges returns a human-readable list of fields that require a
// restart, comparing the effective resolved values of old and new.
//
// Only the `risu:` settings that the daemon reads once at startup qualify: the
// bind address, the data directory, the two concurrency budgets and the two
// inbound HTTP timeouts. Every other field, including `access:`,
// `notifications:` and `warnings:`, is reloadable. A nil old (nothing applied
// yet) or a nil new (structurally invalid) yields no changes: there is nothing
// safe to compare.
func NonReloadableChanges(old, new *config.Config) []string {
	if old == nil || new == nil {
		return nil
	}

	var changes []string
	if old.Risu.Listen != new.Risu.Listen {
		changes = append(changes, fmt.Sprintf("risu.listen %q -> %q", old.Risu.Listen, new.Risu.Listen))
	}
	if old.Risu.DataDir != new.Risu.DataDir {
		changes = append(changes, fmt.Sprintf("risu.data_dir %q -> %q", old.Risu.DataDir, new.Risu.DataDir))
	}
	if old.Risu.Concurrency != new.Risu.Concurrency {
		changes = append(changes, fmt.Sprintf("risu.concurrency %d -> %d", old.Risu.Concurrency, new.Risu.Concurrency))
	}
	if old.Risu.ScriptConcurrency != new.Risu.ScriptConcurrency {
		changes = append(changes, fmt.Sprintf("risu.script_concurrency %d -> %d", old.Risu.ScriptConcurrency, new.Risu.ScriptConcurrency))
	}
	if old.Risu.Networking.ReadTimeout != new.Risu.Networking.ReadTimeout {
		changes = append(changes, fmt.Sprintf("risu.networking.read_timeout %s -> %s",
			old.Risu.Networking.ReadTimeout, new.Risu.Networking.ReadTimeout))
	}
	if old.Risu.Networking.IdleTimeout != new.Risu.Networking.IdleTimeout {
		changes = append(changes, fmt.Sprintf("risu.networking.idle_timeout %s -> %s",
			old.Risu.Networking.IdleTimeout, new.Risu.Networking.IdleTimeout))
	}
	if old.Risu.Networking.OutboundSourceAddress != new.Risu.Networking.OutboundSourceAddress {
		// The field name only: a source address is internal network detail, so
		// the rejection must not print the old or new value into the log.
		changes = append(changes, "risu.networking.outbound_source_address")
	}
	return changes
}
