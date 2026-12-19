package engine

import "github.com/sodawithoutsparkles/uptime-risu/internal/config"

// Warnings returns the environmental warnings of the configuration currently
// applied: the ones GET /api/v1/warnings serves (§4.3). They are the warnings
// the loader reported for this generation, including suppressed ones, which
// carry Diagnostic.Suppressed.
//
// The result is a copy: mutating it does not change the engine's state. A nil
// or empty slice means the active configuration produced no warnings. It is
// safe to call concurrently with Run and Reconfigure; a reload swaps the list
// with the rest of the configuration, so the accessor always observes one
// generation, never a mixture. Like every engine accessor it takes e.mu, so a
// transition sink must not call it.
func (e *Engine) Warnings() []config.Diagnostic {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfg == nil || len(e.cfg.Warnings) == 0 {
		return nil
	}
	return append([]config.Diagnostic(nil), e.cfg.Warnings...)
}
