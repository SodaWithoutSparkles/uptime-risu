package engine

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// tlsHandshakeDelay gives a failing handshake a measurable duration. The
// results row stores whole milliseconds, and a loopback handshake that only
// fails certificate verification can complete in well under one; the delay
// makes "the check measured a latency" deterministic without weakening what is
// asserted.
const tlsHandshakeDelay = 25 * time.Millisecond

// newSelfSignedTLSServer serves a certificate signed by nobody the system trust
// store knows, so a verifying handshake fails with unknown authority. It
// returns the loopback port. No Roots are injectable through the engine, which
// is exactly what the test relies on.
func newSelfSignedTLSServer(t *testing.T) int {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})
	if err != nil {
		t.Fatalf("listen TLS: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				// The client verifies the certificate as soon as it arrives;
				// the delay only makes the failing handshake span at least one
				// whole millisecond.
				time.Sleep(tlsHandshakeDelay)
				_ = conn.(*tls.Conn).Handshake()
			}()
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port
}

// TestTLSMonitorIsScheduledAndProbed covers the engine wiring of the tls type
// (§5.2, §16): schedulable() admits it, runCheck dispatches to check.TLS with
// no injected roots, and the verifying handshake failure is recorded as one
// assertion_failed result with a measured latency. The second monitor declares
// rich_metadata: tls and must still record no metadata, because no verified
// certificate exists to describe (§5.5).
func TestTLSMonitorIsScheduledAndProbed(t *testing.T) {
	port := newSelfSignedTLSServer(t)

	h := newHarness(t, fmt.Sprintf(`
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 5s

monitors:
  - id: tls-plain
    type: tls
    target: 127.0.0.1
    allow_private: true
    port: %d
  - id: tls-rich
    type: tls
    target: 127.0.0.1
    allow_private: true
    port: %d
    rich_metadata: tls
`, port, port))

	h.waitFor("both TLS checks to finish", func() bool {
		return h.resultCount() == 2 && !h.isRunning("tls-plain") && !h.isRunning("tls-rich")
	})

	for _, id := range []string{"tls-plain", "tls-rich"} {
		if got := h.monitorState(id); got != model.StateDown {
			t.Errorf("%s state = %s, want DOWN: an unverifiable chain is a failed assertion", id, got)
		}
		view := monitorView(t, h.snapshot(), id)
		if view.ResultClass != model.ResultAssertionFailed {
			t.Errorf("%s result_class = %q, want %q", id, view.ResultClass, model.ResultAssertionFailed)
		}
		if !strings.Contains(view.Error, "unknown certificate authority") {
			t.Errorf("%s error = %q, want it to name the unknown authority", id, view.Error)
		}
		if view.LatencyMS <= 0 {
			t.Errorf("%s latency_ms = %d, want > 0: the check measured the handshake", id, view.LatencyMS)
		}
		if view.NextCheckAt.IsZero() {
			t.Errorf("%s next_check_at is the zero time; a TLS monitor must be scheduled", id)
		}
	}

	// §5.5: the check failed before it accepted a certificate, so the declared
	// rich metadata has nothing to record.
	for _, id := range []string{"tls-plain", "tls-rich"} {
		if md := resultMetadata(t, h.db, id); md != "" {
			t.Errorf("%s metadata = %q, want empty on a chain failure", id, md)
		}
	}

	// The tls check is in process: it holds no child-process slot (§3.1).
	h.eng.mu.Lock()
	schedulable := h.eng.monitors["tls-plain"].schedulable()
	subprocess := h.eng.monitors["tls-plain"].subprocess()
	h.eng.mu.Unlock()
	if !schedulable {
		t.Error("tls monitor is not schedulable")
	}
	if subprocess {
		t.Error("tls monitor counted as a child-process check; the handshake is in process")
	}
}

// TestTLSMonitorResultIsRecorded checks the durable result row itself, not only
// the engine's in-memory diagnostic: one row per execution with the class and
// the whole-millisecond latency the engine derived.
func TestTLSMonitorResultIsRecorded(t *testing.T) {
	port := newSelfSignedTLSServer(t)
	h := newHarness(t, fmt.Sprintf(`
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 5s

monitors:
  - id: tls
    type: tls
    target: 127.0.0.1
    allow_private: true
    port: %d
`, port))

	h.waitFor("the TLS check to be recorded", func() bool { return h.resultCount() == 1 })

	var class string
	var ok bool
	var latencyMS int64
	err := h.db.ReadDB().QueryRowContext(context.Background(),
		`SELECT result_class, ok, latency_ms FROM results WHERE monitor_id = 'tls' ORDER BY id DESC LIMIT 1`).
		Scan(&class, &ok, &latencyMS)
	if err != nil {
		t.Fatalf("read result row: %v", err)
	}
	if class != string(model.ResultAssertionFailed) || ok {
		t.Errorf("result = class %q ok %v, want assertion_failed/false", class, ok)
	}
	if latencyMS <= 0 {
		t.Errorf("latency_ms = %d, want > 0", latencyMS)
	}
}
