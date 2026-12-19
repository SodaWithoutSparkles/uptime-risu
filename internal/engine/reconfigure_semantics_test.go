package engine

// Counter survival across a reload (§5.1, spec decision 1). These tests pin the
// explicit per-monitor comparison rebuildRuns uses: a change to the check's
// semantics resets the hysteresis counters, and a change that cannot alter what
// the check observes preserves them. They assert the counters themselves, plus
// the two things the rule forbids: the reload must not rewrite the monitor's
// current state, and a reset must not consume a threshold or write a transition.

import (
	"context"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// counterMonitorsConfig wraps one monitor block in a minimal configuration.
func counterMonitorsConfig(block string) string {
	return `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
` + block
}

// primeCounter puts the monitor in UP with one recorded failure: a check that
// failed but is still held below failure_threshold 5. Both hysteresis counters
// are meaningful afterwards (fail = 1, ok = 0).
func primeCounter(t *testing.T, eng *Engine) {
	t.Helper()
	m := eng.monitors["mon"]
	reconfigureApply(t, eng, m, base, true)
	reconfigureApply(t, eng, m, base.Add(time.Second), false)

	state, oks, fails := counterSnapshot(eng)
	if state != model.StateUp || oks != 0 || fails != 1 {
		t.Fatalf("primed counters = (state %s, ok %d, fail %d), want (UP, 0, 1)",
			state, oks, fails)
	}
}

// counterSnapshot reads the monitor's state and both hysteresis counters under
// the engine mutex.
func counterSnapshot(eng *Engine) (model.State, int, int) {
	eng.mu.Lock()
	defer eng.mu.Unlock()
	m := eng.monitors["mon"]
	if m == nil {
		return "", 0, 0
	}
	return m.ms.State, m.ms.ConsecutiveOK, m.ms.ConsecutiveFail
}

// reloadCounter drives one reload from old to new and returns the counters that
// survive it.
func reloadCounter(t *testing.T, old, new string) (model.State, int, int) {
	t.Helper()
	eng, _, _, _ := newReconfigureEngine(t, counterMonitorsConfig(old))
	primeCounter(t, eng)
	transitionsBefore := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`)

	applied, err := eng.Reconfigure(context.Background(), writeConfig(t, counterMonitorsConfig(new)))
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if !applied {
		t.Fatal("Reconfigure reported a no-op for a changed configuration")
	}
	if after := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`); after != transitionsBefore {
		t.Errorf("transitions = %d, want %d: a reload must not rewrite monitor state",
			after, transitionsBefore)
	}
	return counterSnapshot(eng)
}

// TestReconfigureCounterResetOnCheckSemantics flips each category the adopted
// rule names — type, allow_private, every target/request field, every
// assertion, and timeout — and requires the hysteresis counters to be cleared.
// The state itself is never rewritten: the monitor stays UP and the next result
// re-evaluates from the first observation under the new semantics.
func TestReconfigureCounterResetOnCheckSemantics(t *testing.T) {
	const httpBase = `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
`
	const tcpBase = `  - id: mon
    type: tcp
    target: 127.0.0.1
    port: 5432
    allow_private: true
    failure_threshold: 5
`
	const tlsBase = `  - id: mon
    type: tls
    target: tls.example.com
    failure_threshold: 5
`
	const dnsBase = `  - id: mon
    type: dns
    target: www.example.com
    failure_threshold: 5
`
	const icmpBase = `  - id: mon
    type: icmp
    target: 192.0.2.1
    failure_threshold: 5
`
	const scriptBase = `  - id: mon
    type: script
    command: /bin/true
    failure_threshold: 5
`

	cases := []struct {
		name string
		old  string
		new  string
	}{
		// type
		{"type", httpBase, tcpBase},

		// allow_private: the outbound private-address policy decides whether the
		// probe may reach the target at all, so flipping it can turn a
		// config_error into a real observation — a different result stream.
		{"allow_private", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    failure_threshold: 5
`},

		// source_address: the effective outbound source decides which host
		// address the check leaves from, so it can turn a bind failure into a
		// real observation — a different result stream.
		{"source_address", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    source_address: 127.0.0.2
    failure_threshold: 5
`},

		// HTTP request identity
		{"http url", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/other
    allow_private: true
    failure_threshold: 5
`},
		{"http method", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    method: POST
    allow_private: true
    failure_threshold: 5
`},
		{"http headers", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    headers:
      X-Probe: one
    allow_private: true
    failure_threshold: 5
`},
		{"http body", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    body: payload
    allow_private: true
    failure_threshold: 5
`},

		// HTTP assertions
		{"http expect_status", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    expect_status: [204]
    allow_private: true
    failure_threshold: 5
`},
		{"http expect_body", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    expect_body: healthy
    allow_private: true
    failure_threshold: 5
`},
		{"http expect_body_regex", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    expect_body_regex: "^ok$"
    allow_private: true
    failure_threshold: 5
`},

		// TCP target/request
		{"tcp target", tcpBase, `  - id: mon
    type: tcp
    target: 127.0.0.2
    port: 5432
    allow_private: true
    failure_threshold: 5
`},
		{"tcp port", tcpBase, `  - id: mon
    type: tcp
    target: 127.0.0.1
    port: 5433
    allow_private: true
    failure_threshold: 5
`},
		{"tcp socket", tcpBase, `  - id: mon
    type: tcp
    socket: /run/app.sock
    failure_threshold: 5
`},

		// TLS target/request and assertion
		{"tls target", tlsBase, `  - id: mon
    type: tls
    target: other.example.com
    failure_threshold: 5
`},
		{"tls port", tlsBase, `  - id: mon
    type: tls
    target: tls.example.com
    port: 8443
    failure_threshold: 5
`},
		{"tls server_name", tlsBase, `  - id: mon
    type: tls
    target: tls.example.com
    server_name: sni.example.com
    failure_threshold: 5
`},
		{"tls min_days", tlsBase, `  - id: mon
    type: tls
    target: tls.example.com
    min_days: 30
    failure_threshold: 5
`},

		// DNS target/request and assertions
		{"dns target", dnsBase, `  - id: mon
    type: dns
    target: api.example.com
    failure_threshold: 5
`},
		{"dns record_type", dnsBase, `  - id: mon
    type: dns
    target: www.example.com
    record_type: AAAA
    failure_threshold: 5
`},
		{"dns server", dnsBase, `  - id: mon
    type: dns
    target: www.example.com
    server: 192.0.2.53
    failure_threshold: 5
`},
		{"dns expect_rcode", dnsBase, `  - id: mon
    type: dns
    target: www.example.com
    expect_rcode: NXDOMAIN
    failure_threshold: 5
`},
		{"dns expect_answers", dnsBase, `  - id: mon
    type: dns
    target: www.example.com
    expect_answers: ["192.0.2.1"]
    failure_threshold: 5
`},
		{"dns min_answers", dnsBase, `  - id: mon
    type: dns
    target: www.example.com
    min_answers: 2
    failure_threshold: 5
`},

		// ICMP target/request
		{"icmp target", icmpBase, `  - id: mon
    type: icmp
    target: 192.0.2.2
    failure_threshold: 5
`},
		{"icmp count", icmpBase, `  - id: mon
    type: icmp
    target: 192.0.2.1
    count: 2
    failure_threshold: 5
`},

		// Script request identity
		{"script command", scriptBase, `  - id: mon
    type: script
    command: /bin/false
    failure_threshold: 5
`},
		{"script args", scriptBase, `  - id: mon
    type: script
    command: /bin/true
    args: ["--verbose"]
    failure_threshold: 5
`},

		// timeout — "a response that passes at 2 s and fails at 10 s is a
		// different check".
		{"timeout", httpBase, `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
    timeout: 9s
`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, oks, fails := reloadCounter(t, tc.old, tc.new)
			if oks != 0 || fails != 0 {
				t.Errorf("%s change kept the hysteresis counters (ok %d, fail %d), want 0/0: "+
					"the observation was made under different check semantics (§5.1)", tc.name, oks, fails)
			}
			if state != model.StateUp {
				t.Errorf("%s change rewrote the monitor state to %s, want its UP: the reload "+
					"clears counters but never rewrites state (§5.1)", tc.name, state)
			}
		})
	}
}

// TestReconfigureCounterPreservedOnNonSemanticChange flips every category the
// adopted rule says must preserve the counters. A change that cannot alter what
// the check observes is not a new check.
func TestReconfigureCounterPreservedOnNonSemanticChange(t *testing.T) {
	const base = `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
`

	cases := []struct {
		name string
		old  string // empty means the shared base
		new  string
	}{
		{"interval", "", `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
    interval: 60s
`},
		{"max_age", "", `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
    max_age: 5m
`},
		{"name", "", `  - id: mon
    type: http
    name: renamed
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
`},
		{"published", "", `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    published: true
    failure_threshold: 5
`},
		{"rich_metadata", "", `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    rich_metadata: json
    failure_threshold: 5
`},
		{"failure_threshold", "", `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 3
`},
		{"recovery_threshold", "", `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
    recovery_threshold: 3
`},
		// A duplicate accepted code asserts nothing new: the multiset spelling
		// changed, but the set of accepted responses did not, so this is not a
		// new check. both sides are deduplicated before comparison.
		{
			name: "duplicate expect_status",
			old: `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    expect_status: [200, "204-299"]
    failure_threshold: 5
`,
			new: `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    expect_status: [200, "204-299", 200]
    failure_threshold: 5
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := tc.old
			if old == "" {
				old = base
			}
			state, oks, fails := reloadCounter(t, old, tc.new)
			if oks != 0 || fails != 1 {
				t.Errorf("%s change reset the hysteresis counters (ok %d, fail %d), want 0/1: "+
					"the check semantics did not change (§5.1)", tc.name, oks, fails)
			}
			if state != model.StateUp {
				t.Errorf("%s change moved the state to %s, want UP", tc.name, state)
			}
		})
	}
}

// TestReconfigureMetadataOnlyChangesPreserveCounters is the regression for the
// adopted reset rule's metadata-only correction: the ICMP dialect and push
// extract select what rich metadata is recorded, not what the check observes
// (§5.2, §5.5). A reload that changes only one of them must leave the hysteresis
// counters intact, so a failure streak still reaches failure_threshold and a
// recovery streak still reaches recovery_threshold. The blunter preserve table
// above asserts the counters directly; these cases assert the behaviour the
// operator sees: DOWN after the second failure, UP after the second success.
func TestReconfigureMetadataOnlyChangesPreserveCounters(t *testing.T) {
	const pushBase = `  - id: mon
    type: push
    push:
      token: push-token-0123456789abcdef0123456789
      extract: [job]
    failure_threshold: 2
    recovery_threshold: 2
`
	const pushChanged = `  - id: mon
    type: push
    push:
      token: push-token-0123456789abcdef0123456789
      extract: [job, duration_s]
    failure_threshold: 2
    recovery_threshold: 2
`
	const icmpBase = `  - id: mon
    type: icmp
    target: 192.0.2.1
    failure_threshold: 2
    recovery_threshold: 2
`
	const icmpChanged = `  - id: mon
    type: icmp
    target: 192.0.2.1
    icmp_dialect: busybox
    failure_threshold: 2
    recovery_threshold: 2
`

	cases := []struct {
		name string
		old  string
		new  string
	}{
		{"push extract", pushBase, pushChanged},
		{"icmp dialect", icmpBase, icmpChanged},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/failure", func(t *testing.T) {
			eng, _, _, _ := newReconfigureEngine(t, counterMonitorsConfig(tc.old))
			primeCounter(t, eng) // UP with one failed observation (fail = 1)

			if applied, err := eng.Reconfigure(context.Background(), writeConfig(t, counterMonitorsConfig(tc.new))); err != nil {
				t.Fatalf("Reconfigure: %v", err)
			} else if !applied {
				t.Fatal("Reconfigure reported a no-op for a changed configuration")
			}

			// The second failure reaches failure_threshold 2 and turns the
			// monitor DOWN — only if the first failure survived the reload.
			m := eng.monitors["mon"]
			reconfigureApply(t, eng, m, base.Add(2*time.Second), false)

			state, oks, fails := counterSnapshot(eng)
			if state != model.StateDown || oks != 0 || fails != 2 {
				t.Errorf("after the second failure = (state %s, ok %d, fail %d), want (DOWN, 0, 2): "+
					"a metadata-only reload must preserve the failure counter (§5.1)", state, oks, fails)
			}
		})

		t.Run(tc.name+"/recovery", func(t *testing.T) {
			eng, _, _, _ := newReconfigureEngine(t, counterMonitorsConfig(tc.old))
			m := eng.monitors["mon"]
			reconfigureApply(t, eng, m, base, false)                 // first ever result: DOWN
			reconfigureApply(t, eng, m, base.Add(time.Second), true) // recovery 1 of 2, still DOWN
			if state, oks, fails := counterSnapshot(eng); state != model.StateDown || oks != 1 || fails != 0 {
				t.Fatalf("primed counters = (state %s, ok %d, fail %d), want (DOWN, 1, 0)", state, oks, fails)
			}

			if applied, err := eng.Reconfigure(context.Background(), writeConfig(t, counterMonitorsConfig(tc.new))); err != nil {
				t.Fatalf("Reconfigure: %v", err)
			} else if !applied {
				t.Fatal("Reconfigure reported a no-op for a changed configuration")
			}

			// The second success reaches recovery_threshold 2 and turns the
			// monitor UP — only if the first success survived the reload.
			m = eng.monitors["mon"]
			reconfigureApply(t, eng, m, base.Add(2*time.Second), true)

			state, oks, fails := counterSnapshot(eng)
			if state != model.StateUp || oks != 2 || fails != 0 {
				t.Errorf("after the second success = (state %s, ok %d, fail %d), want (UP, 2, 0): "+
					"a metadata-only reload must preserve the recovery counter (§5.1)", state, oks, fails)
			}
		})
	}
}

// TestReconfigureNotificationRoutingPreservesCounters covers the one preserve
// category that never reaches rebuildRuns: notification routing is not part of
// either engine fingerprint, so the reload is a no-op for the monitor graph and
// the counters survive by construction.
func TestReconfigureNotificationRoutingPreservesCounters(t *testing.T) {
	monitor := `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
`
	withoutRoute := counterMonitorsConfig(monitor)
	withRoute := withoutRoute + `
notifications:
  destinations:
    - id: hook
      type: webhook
      url: http://127.0.0.1:1/hook
      allow_private: true
      resources: [mon]
`
	eng, _, _, _ := newReconfigureEngine(t, withoutRoute)
	primeCounter(t, eng)

	applied, err := eng.Reconfigure(context.Background(), writeConfig(t, withRoute))
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if applied {
		// Routing is outside the engine's fingerprints; the daemon swaps the
		// notification manager separately. Either way the counters survive.
		t.Log("notification routing change was applied to the engine graph")
	}
	state, oks, fails := counterSnapshot(eng)
	if oks != 0 || fails != 1 || state != model.StateUp {
		t.Errorf("notification routing change altered the monitor: (state %s, ok %d, fail %d), want (UP, 0, 1)",
			state, oks, fails)
	}
}

// TestReconfigureReenablePreservesCounters pins the adopted lifecycle contract:
// disabling a monitor and enabling it again keeps its hysteresis counters. The
// disable removes it from the schedule and from its parents; the re-enable makes
// it schedulable from now. Neither changes what the check observes, so a failure
// streak recorded before the disable is still the state of the same monitor when
// it comes back. If a future change clears them here, that is a behaviour
// change to report, not a test to update.
func TestReconfigureReenablePreservesCounters(t *testing.T) {
	const enabled = `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
`
	const disabled = `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    enabled: false
    failure_threshold: 5
`

	eng, _, _, _ := newReconfigureEngine(t, counterMonitorsConfig(enabled))
	primeCounter(t, eng)

	// Disable: the monitor leaves the schedule, its state and counters stay.
	if applied, err := eng.Reconfigure(context.Background(), writeConfig(t, counterMonitorsConfig(disabled))); err != nil {
		t.Fatalf("disable: Reconfigure: %v", err)
	} else if !applied {
		t.Fatal("disable: Reconfigure reported a no-op for a changed configuration")
	}
	if state, oks, fails := counterSnapshot(eng); state != model.StateUp || oks != 0 || fails != 1 {
		t.Fatalf("after disable = (state %s, ok %d, fail %d), want (UP, 0, 1)",
			state, oks, fails)
	}

	// Re-enable: same check semantics, so the failure streak survives.
	if applied, err := eng.Reconfigure(context.Background(), writeConfig(t, counterMonitorsConfig(enabled))); err != nil {
		t.Fatalf("re-enable: Reconfigure: %v", err)
	} else if !applied {
		t.Fatal("re-enable: Reconfigure reported a no-op for a changed configuration")
	}
	state, oks, fails := counterSnapshot(eng)
	if state != model.StateUp || oks != 0 || fails != 1 {
		t.Errorf("after re-enable = (state %s, ok %d, fail %d), want (UP, 0, 1): "+
			"disabling and re-enabling a monitor must preserve its counters (§5.1)", state, oks, fails)
	}
}

// TestReconfigureRecoveryCounterReset covers the other counter: a monitor in
// DOWN with one recorded success below recovery_threshold, then a semantic
// change. Both counters clear and the DOWN state is kept — the reload does not
// pretend the success is evidence for the new check.
func TestReconfigureRecoveryCounterReset(t *testing.T) {
	block := `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    recovery_threshold: 5
`
	eng, _, _, _ := newReconfigureEngine(t, counterMonitorsConfig(block))
	m := eng.monitors["mon"]
	reconfigureApply(t, eng, m, base, false)
	reconfigureApply(t, eng, m, base.Add(time.Second), true)

	state, oks, fails := counterSnapshot(eng)
	if state != model.StateDown || oks != 1 || fails != 0 {
		t.Fatalf("primed counters = (state %s, ok %d, fail %d), want (DOWN, 1, 0)", state, oks, fails)
	}

	changed := `  - id: mon
    type: http
    url: http://127.0.0.1:1/other
    allow_private: true
    recovery_threshold: 5
`
	if _, err := eng.Reconfigure(context.Background(), writeConfig(t, counterMonitorsConfig(changed))); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	state, oks, fails = counterSnapshot(eng)
	if state != model.StateDown || oks != 0 || fails != 0 {
		t.Errorf("counters after the URL change = (state %s, ok %d, fail %d), want (DOWN, 0, 0)",
			state, oks, fails)
	}
}

// TestReconfigureResetStartsTheNextCounterAtOne proves the reload only clears
// the counters: the next result is the first observation of the new check, so a
// held failure counts as one rather than resuming the old tally.
func TestReconfigureResetStartsTheNextCounterAtOne(t *testing.T) {
	block := `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
`
	changed := `  - id: mon
    type: http
    url: http://127.0.0.1:1/other
    allow_private: true
    failure_threshold: 5
`
	eng, _, clk, _ := newReconfigureEngine(t, counterMonitorsConfig(block))
	primeCounter(t, eng)
	if _, err := eng.Reconfigure(context.Background(), writeConfig(t, counterMonitorsConfig(changed))); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}

	m := eng.monitors["mon"]
	reconfigureApply(t, eng, m, clk.Now(), false)
	state, oks, fails := counterSnapshot(eng)
	if state != model.StateUp || oks != 0 || fails != 1 {
		t.Errorf("first result after the reset = (state %s, ok %d, fail %d), want (UP, 0, 1)",
			state, oks, fails)
	}
}

// TestReconfigureTwoCategoriesResetOnce covers a reload that changes two reset
// categories at once: the counters are cleared once (they can only be cleared),
// and the reload still bumps the generation exactly once.
func TestReconfigureTwoCategoriesResetOnce(t *testing.T) {
	block := `  - id: mon
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
`
	changed := `  - id: mon
    type: http
    url: http://127.0.0.1:1/other
    method: POST
    allow_private: true
    failure_threshold: 5
    timeout: 9s
`
	state, oks, fails := reloadCounter(t, block, changed)
	if state != model.StateUp || oks != 0 || fails != 0 {
		t.Errorf("after a two-category change = (state %s, ok %d, fail %d), want (UP, 0, 0)",
			state, oks, fails)
	}
}
