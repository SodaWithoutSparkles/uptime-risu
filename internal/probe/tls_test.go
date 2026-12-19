package probe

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

// tlsHandshakeDelay makes the failing handshake span at least one whole
// millisecond, so the latency assertion does not depend on loopback scheduling.
const tlsHandshakeDelay = 25 * time.Millisecond

// selfSignedTLSPort starts a TLS listener whose certificate no system trust
// store knows and returns its loopback port.
func selfSignedTLSPort(t *testing.T) int {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(11),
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
				time.Sleep(tlsHandshakeDelay)
				_ = conn.(*tls.Conn).Handshake()
			}()
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port
}

// TestRunProbeTLSMonitor covers the probe wiring of the tls type (§5.2, §19.3):
// a probe selects it like any other active check, dispatches it to check.TLS
// and reports the verifying handshake failure as DOWN/assertion_failed. The
// check is in process, so it must not count against the child-process cap.
func TestRunProbeTLSMonitor(t *testing.T) {
	port := selfSignedTLSPort(t)

	cfg := loadConfig(t, fmt.Sprintf(`
defaults:
  timeout: 5s
monitors:
  - id: tls-bad
    type: tls
    target: 127.0.0.1
    port: %d
    allow_private: true
    rich_metadata: tls
`, port))

	report := Run(context.Background(), cfg, Options{Concurrency: 2})
	if report.Err != nil {
		t.Fatalf("Run: %v", report.Err)
	}
	if len(report.Probed) != 1 {
		t.Fatalf("probed %d monitors, want 1: %+v", len(report.Probed), report.Probed)
	}

	got := resultsByName(report)["tls-bad"]
	if got.State != model.StateDown {
		t.Errorf("state = %s, want DOWN", got.State)
	}
	if got.Class != model.ResultAssertionFailed {
		t.Errorf("class = %s, want assertion_failed (detail %q)", got.Class, got.Detail)
	}
	if !strings.Contains(got.Detail, "unknown certificate authority") {
		t.Errorf("detail = %q, want it to name the unknown authority", got.Detail)
	}
	if got.Latency <= 0 {
		t.Errorf("latency = %s, want > 0", got.Latency)
	}
	// §5.5: no verified certificate, so rich_metadata: tls records nothing.
	if len(got.Metadata) != 0 {
		t.Errorf("metadata = %v, want empty on a chain failure", got.Metadata)
	}
	if !got.Probed {
		t.Error("Probed = false, want true")
	}

	if spawnsChild(cfg.Monitors[0]) {
		t.Error("tls monitor counted as a child-process check; the handshake is in process (§3.1)")
	}
}
