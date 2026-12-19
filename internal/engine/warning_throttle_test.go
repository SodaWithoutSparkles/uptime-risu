package engine

import (
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
)

// TestWarningLimiter pins the throttle rule: the first occurrence of a
// (monitor, warning) pair is allowed immediately, repeats inside the window are
// suppressed, a different warning or a different monitor is independent, and
// the pair is allowed again once the window has passed on the monotonic clock.
func TestWarningLimiter(t *testing.T) {
	clk := clock.NewFake(base)
	var lim warningLimiter

	if !lim.allow(clk.Monotonic(), "web", "metadata.json_invalid") {
		t.Fatal("first occurrence was suppressed; the first warning must always be logged")
	}
	if lim.allow(clk.Monotonic(), "web", "metadata.json_invalid") {
		t.Error("an immediate repeat was logged; the pair is within its window")
	}
	if !lim.allow(clk.Monotonic(), "web", "metadata.json_partial") {
		t.Error("a different warning on the same monitor was suppressed; the key includes the warning id")
	}
	if !lim.allow(clk.Monotonic(), "api", "metadata.json_invalid") {
		t.Error("the same warning on another monitor was suppressed; the key includes the monitor id")
	}

	clk.Advance(warningLogInterval - time.Second)
	if lim.allow(clk.Monotonic(), "web", "metadata.json_invalid") {
		t.Error("the repeat was logged before the window elapsed")
	}

	clk.Advance(time.Second)
	if !lim.allow(clk.Monotonic(), "web", "metadata.json_invalid") {
		t.Error("the repeat was still suppressed after the window elapsed")
	}
}

// TestWarningLimiterUsesMonotonicTime: a wall-clock step must not replay a
// suppressed warning, and must not extend its suppression either. The limiter
// reads the monotonic axis, so a step in either direction is invisible to it.
func TestWarningLimiterUsesMonotonicTime(t *testing.T) {
	clk := clock.NewFake(base)
	var lim warningLimiter

	if !lim.allow(clk.Monotonic(), "web", "metadata.json_invalid") {
		t.Fatal("first occurrence was suppressed")
	}

	clk.SetWall(base.Add(24 * time.Hour))
	if lim.allow(clk.Monotonic(), "web", "metadata.json_invalid") {
		t.Error("a wall-clock step replayed the warning; the window is measured on the monotonic axis")
	}

	clk.SetWall(base.Add(-24 * time.Hour))
	clk.Advance(warningLogInterval)
	if !lim.allow(clk.Monotonic(), "web", "metadata.json_invalid") {
		t.Error("a wall-clock step extended the suppression; only monotonic elapsed time counts")
	}
}

// TestWarningLimiterPrunesExpiredKeys bounds the limiter's map: a reconfigured
// daemon accumulates (monitor, warning) pairs, and an expired one is dropped
// once the map passes its size threshold.
func TestWarningLimiterPrunesExpiredKeys(t *testing.T) {
	clk := clock.NewFake(base)
	var lim warningLimiter

	for i := 0; i < warningLimiterPruneAt; i++ {
		lim.allow(clk.Monotonic(), "monitor", string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	if len(lim.last) != warningLimiterPruneAt {
		t.Fatalf("limiter holds %d keys, want %d", len(lim.last), warningLimiterPruneAt)
	}

	clk.Advance(warningLogInterval)
	if !lim.allow(clk.Monotonic(), "fresh", "metadata.json_invalid") {
		t.Fatal("a new key was suppressed")
	}
	if len(lim.last) != 1 {
		t.Errorf("limiter holds %d keys after prune, want only the new one", len(lim.last))
	}
}
