package clock

// Unit tests for the clock-step detector (§5.4.4). The detector samples a
// (wall, monotonic) pair and reports a material divergence: |Δwall − Δmono| at
// or above the threshold. It re-baselines after every sample and rate-limits
// reports to one per StepReportInterval, measured on the monotonic axis so a
// wall step cannot throttle itself.

import (
	"testing"
	"time"
)

var stepBaseWall = time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)

// sampleFake feeds the detector one (wall, monotonic) pair from a Fake clock.
// The Fake keeps the axes independent: Advance moves both, SetWall moves only
// the wall clock (§5.4.4, invariant 9).
func sampleFake(d *StepDetector, f *Fake) (Step, bool) {
	return d.Sample(f.Now(), f.Monotonic().Since(Mono{}))
}

// TestStepDetectorNoStep asserts that an identical advance on both axes is not
// reported: ordinary time passing is not a clock step.
func TestStepDetectorNoStep(t *testing.T) {
	d := NewStepDetector()
	wall, mono := stepBaseWall, time.Duration(0)
	if step, ok := d.Sample(wall, mono); ok {
		t.Fatalf("first sample reported a step (%+v); the first sample is a baseline", step)
	}
	for i := 1; i <= 20; i++ {
		wall = wall.Add(250 * time.Millisecond)
		mono += 250 * time.Millisecond
		if step, ok := d.Sample(wall, mono); ok {
			t.Fatalf("sample %d reported a step (%+v) although wall and monotonic advanced together", i, step)
		}
	}
}

// TestStepDetectorForwardAndBackward covers the sign of the measured delta: a
// forward wall step reports the step size, a backward step reports it negative.
func TestStepDetectorForwardAndBackward(t *testing.T) {
	t.Run("forward", func(t *testing.T) {
		d := NewStepDetector()
		d.Sample(stepBaseWall, 0)
		step, ok := d.Sample(stepBaseWall.Add(10*time.Second), time.Second)
		if !ok {
			t.Fatal("a 9s forward divergence was not reported")
		}
		if step.Delta != 9*time.Second {
			t.Errorf("Delta = %s, want 9s (Δwall 10s − Δmono 1s)", step.Delta)
		}
		if !step.Forward() {
			t.Errorf("Forward() = false for Delta %s, want true", step.Delta)
		}
	})

	t.Run("backward", func(t *testing.T) {
		d := NewStepDetector()
		d.Sample(stepBaseWall, 0)
		step, ok := d.Sample(stepBaseWall.Add(-5*time.Second), 2*time.Second)
		if !ok {
			t.Fatal("a 7s backward divergence was not reported")
		}
		if step.Delta != -7*time.Second {
			t.Errorf("Delta = %s, want -7s (Δwall −5s − Δmono 2s)", step.Delta)
		}
		if step.Forward() {
			t.Errorf("Forward() = true for Delta %s, want false", step.Delta)
		}
	})
}

// TestStepDetectorThresholdBoundary pins the comparison: exactly the threshold
// is a step, one nanosecond below it is not.
func TestStepDetectorThresholdBoundary(t *testing.T) {
	t.Run("exactly the threshold", func(t *testing.T) {
		d := NewStepDetector()
		d.Sample(stepBaseWall, 0)
		if _, ok := d.Sample(stepBaseWall.Add(StepThreshold), 0); !ok {
			t.Errorf("divergence == %s was not reported; the threshold is inclusive", StepThreshold)
		}
	})

	t.Run("just below the threshold", func(t *testing.T) {
		d := NewStepDetector()
		d.Sample(stepBaseWall, 0)
		if _, ok := d.Sample(stepBaseWall.Add(StepThreshold-time.Nanosecond), 0); ok {
			t.Errorf("divergence %s was reported; the threshold is %s", StepThreshold-time.Nanosecond, StepThreshold)
		}
	})

	t.Run("negative boundary", func(t *testing.T) {
		d := NewStepDetector()
		d.Sample(stepBaseWall, 0)
		if _, ok := d.Sample(stepBaseWall.Add(-StepThreshold), 0); !ok {
			t.Errorf("backward divergence == -%s was not reported; the threshold is on the absolute value", StepThreshold)
		}
	})
}

// TestStepDetectorRateLimit asserts at most one report per StepReportInterval,
// and that the suppression ends when the interval has passed. The window is
// measured on the monotonic axis.
func TestStepDetectorRateLimit(t *testing.T) {
	d := NewStepDetector()
	wall := stepBaseWall
	mono := time.Duration(0)
	d.Sample(wall, mono)

	wall = wall.Add(3 * time.Second)
	mono += time.Second
	if _, ok := d.Sample(wall, mono); !ok {
		t.Fatal("the first divergence was suppressed")
	}

	// A second, larger step inside the window is measured and re-baselined but
	// not reported.
	wall = wall.Add(4 * time.Second)
	mono += time.Second
	if step, ok := d.Sample(wall, mono); ok {
		t.Fatalf("second report inside the window was emitted (%+v); at most one per %s is allowed",
			step, StepReportInterval)
	}

	// Just before the window ends from the first report: still suppressed.
	elapsed := StepReportInterval - time.Nanosecond
	mono += elapsed
	wall = wall.Add(elapsed) // identical advance on both axes
	if _, ok := d.Sample(wall, mono); ok {
		t.Fatal("a report was emitted before the rate-limit window ended")
	}

	// At the window boundary a new divergence reports again.
	mono += time.Nanosecond
	wall = wall.Add(time.Nanosecond + 3*time.Second)
	if _, ok := d.Sample(wall, mono); !ok {
		t.Errorf("no report at the end of the rate-limit window (monotonic elapsed %s)", StepReportInterval)
	}
}

// TestStepDetectorRebaselinesAfterStep proves the detector re-baselines after
// reporting: the residual offset does not keep firing every sample, so the
// suppression window is not the only thing hiding a persistent offset.
func TestStepDetectorRebaselinesAfterStep(t *testing.T) {
	d := NewStepDetector()
	d.Sample(stepBaseWall, 0)

	wall := stepBaseWall.Add(3 * time.Second)
	mono := time.Second
	if _, ok := d.Sample(wall, mono); !ok {
		t.Fatal("the 2s forward step was not reported")
	}

	// Move both axes together past the rate-limit window. If the detector kept
	// the pre-step baseline, the 2s offset would be reported again here.
	wall = wall.Add(StepReportInterval + time.Second)
	mono += StepReportInterval + time.Second
	if step, ok := d.Sample(wall, mono); ok {
		t.Errorf("the old offset was reported again (%+v); the detector must re-baseline after a step", step)
	}
}

// TestStepDetectorWithFakeClock covers the two Fake operations that model §5.4.4:
// Advance moves both axes and is never a step, while SetWall moves the wall
// clock alone and is reported. The detector is fed exactly as the daemon feeds
// it, through the Clock interface.
func TestStepDetectorWithFakeClock(t *testing.T) {
	f := NewFake(stepBaseWall)
	d := NewStepDetector()
	if step, ok := sampleFake(d, f); ok {
		t.Fatalf("first sample reported a step (%+v)", step)
	}

	f.Advance(2 * time.Minute)
	if step, ok := sampleFake(d, f); ok {
		t.Fatalf("Advance reported a step (%+v); it moves both axes", step)
	}

	f.SetWall(f.Now().Add(3 * time.Second))
	step, ok := sampleFake(d, f)
	if !ok {
		t.Fatal("SetWall did not report a forward step")
	}
	if step.Delta != 3*time.Second {
		t.Errorf("Delta = %s, want 3s", step.Delta)
	}

	f.Advance(StepReportInterval)
	f.SetWall(f.Now().Add(-4 * time.Second))
	step, ok = sampleFake(d, f)
	if !ok {
		t.Fatal("SetWall did not report a backward step after the window")
	}
	if step.Delta != -4*time.Second {
		t.Errorf("Delta = %s, want -4s (backward)", step.Delta)
	}
}

// TestStepDetectorNilIsSafe documents the engine's optional use: a nil detector
// reports nothing rather than panicking, so a hand-built Engine without one is
// still total.
func TestStepDetectorNilIsSafe(t *testing.T) {
	var d *StepDetector
	if step, ok := d.Sample(stepBaseWall, 0); ok {
		t.Fatalf("nil detector reported %+v", step)
	}
}
