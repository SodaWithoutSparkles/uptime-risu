// Unit tests for the TLS checker.
//
// Every expectation is a transcription of docs/development/spec.md §5.2
// (a successful TLS connection requires a verified chain), §5.4.3 (execution
// errors are DOWN; result_class is a diagnostic), §5.5 (rich metadata are
// bounded and never affect state) and §3.1 (deadlines are always enforced).
//
// The tests are hermetic: certificates are minted in memory with
// x509.CreateCertificate and served by real tls.Listen servers on loopback.
// Nothing is written to disk and nothing talks to the network beyond
// 127.0.0.1.
package check

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// testCA is a self-signed certificate authority plus a pool that trusts it.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

// newTestCA mints a self-signed CA with the given common name.
func newTestCA(t *testing.T, commonName string) *testCA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// leafOptions describes the server certificate a test wants.
type leafOptions struct {
	ca          *testCA
	commonName  string
	dnsNames    []string
	ipAddresses []net.IP
	serial      *big.Int
	notBefore   time.Time
	notAfter    time.Time
}

// mintLeaf mints a server certificate signed by o.ca.
func mintLeaf(t *testing.T, o leafOptions) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	serial := o.serial
	if serial == nil {
		serial = big.NewInt(42)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: o.commonName},
		DNSNames:              o.dnsNames,
		IPAddresses:           o.ipAddresses,
		NotBefore:             o.notBefore,
		NotAfter:              o.notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, o.ca.cert, &key.PublicKey, o.ca.key)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startTLSServer serves cert on an IPv4 loopback listener and completes a
// handshake for every connection it accepts.
func startTLSServer(t *testing.T, cert tls.Certificate) (host string, port int) {
	t.Helper()
	return startTLSConfigServer(t, &tls.Config{Certificates: []tls.Certificate{cert}})
}

// startTLSConfigServer serves an arbitrary TLS configuration on an IPv4
// loopback listener.
func startTLSConfigServer(t *testing.T, cfg *tls.Config) (host string, port int) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return serveTLSConfig(t, ln, cfg)
}

// serveTLS wraps an existing listener in TLS and serves cert on it, so a test
// can choose the address family. The listener is closed at test cleanup.
func serveTLS(t *testing.T, ln net.Listener, cert tls.Certificate) (host string, port int) {
	t.Helper()
	return serveTLSConfig(t, ln, &tls.Config{Certificates: []tls.Certificate{cert}})
}

// serveTLSConfig serves cfg on ln and completes a handshake for every accepted
// connection.
func serveTLSConfig(t *testing.T, ln net.Listener, cfg *tls.Config) (host string, port int) {
	t.Helper()

	tlsLn := tls.NewListener(ln, cfg)
	t.Cleanup(func() { tlsLn.Close() })

	go func() {
		for {
			conn, err := tlsLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				// The client's handshake only completes when the server
				// answers; the connection is then dropped because the TLS
				// check has nothing to exchange after the handshake.
				_ = conn.(*tls.Conn).Handshake()
			}()
		}
	}()

	return tcpAddr(t, tlsLn)
}

// garbageServer accepts TCP connections and writes payload instead of a TLS
// record, then keeps the connection open until the client hangs up.
func garbageServer(t *testing.T, payload string) (host string, port int) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if _, err := io.WriteString(conn, payload); err != nil {
					return
				}
				// Drain until the client closes, so the payload reaches it
				// before the FIN.
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()

	return tcpAddr(t, ln)
}

// checkTLSClass asserts the class, the OK invariant and the diagnostic bound.
func checkTLSClass(t *testing.T, o Outcome, want model.ResultClass) {
	t.Helper()

	if o.Class != want {
		t.Fatalf("Class = %q, want %q (err %q)", o.Class, want, o.Err)
	}
	if wantOK := want == model.ResultOK; o.OK != wantOK {
		t.Fatalf("OK = %v with class %q, want %v", o.OK, want, wantOK)
	}
	if o.Metadata == nil {
		t.Fatal("Metadata is nil; a result always exposes a map")
	}
	if len(o.Err) > maxErrLen {
		t.Fatalf("Err is %d bytes, want at most %d: %q", len(o.Err), maxErrLen, o.Err)
	}
}

// metadataString reads a string field from rich metadata.
func metadataString(t *testing.T, md map[string]any, key string) string {
	t.Helper()
	got, ok := md[key].(string)
	if !ok {
		t.Fatalf("Metadata[%q] = %v (%T), want string", key, md[key], md[key])
	}
	return got
}

func TestTLS_HealthyCertificateIsOK(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)
	const serial = int64(0x1234abcd)
	notAfter := now.Add(365 * 24 * time.Hour)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: "api.example",
		dnsNames:   []string{"api.example", "localhost"},
		serial:     big.NewInt(serial),
		notBefore:  now.Add(-time.Hour),
		notAfter:   notAfter,
	}))

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		ServerName:   "api.example",
		Timeout:      testTimeout,
		RichMetadata: true,
		Roots:        ca.pool,
		Now:          now,
	})
	checkTLSClass(t, o, model.ResultOK)
	if o.Err != "" {
		t.Errorf("Err = %q, want empty on success", o.Err)
	}
	if o.Latency <= 0 {
		t.Errorf("Latency = %s, want > 0", o.Latency)
	}

	if got := metadataString(t, o.Metadata, "tls_subject"); !strings.Contains(got, "api.example") {
		t.Errorf("tls_subject = %q, want it to contain api.example", got)
	}
	if got := metadataString(t, o.Metadata, "tls_issuer"); !strings.Contains(got, "risu-test-ca") {
		t.Errorf("tls_issuer = %q, want it to contain risu-test-ca", got)
	}
	if got, want := metadataString(t, o.Metadata, "tls_not_before"),
		now.Add(-time.Hour).Format(time.RFC3339); got != want {
		t.Errorf("tls_not_before = %q, want %q", got, want)
	}
	if got, want := metadataString(t, o.Metadata, "tls_not_after"),
		notAfter.Format(time.RFC3339); got != want {
		t.Errorf("tls_not_after = %q, want %q", got, want)
	}
	if got := o.Metadata["tls_days_remaining"]; got != 365 {
		t.Errorf("tls_days_remaining = %v, want 365", got)
	}
	if got, want := metadataString(t, o.Metadata, "tls_serial"), fmt.Sprintf("%x", serial); got != want {
		t.Errorf("tls_serial = %q, want %q", got, want)
	}
	names, ok := o.Metadata["tls_dns_names"].([]string)
	if !ok {
		t.Fatalf("tls_dns_names = %v (%T), want []string",
			o.Metadata["tls_dns_names"], o.Metadata["tls_dns_names"])
	}
	if len(names) != 2 || names[0] != "api.example" || names[1] != "localhost" {
		t.Errorf("tls_dns_names = %v, want [api.example localhost]", names)
	}
	if got := metadataString(t, o.Metadata, "tls_version"); !strings.HasPrefix(got, "TLS ") {
		t.Errorf("tls_version = %q, want a TLS version name", got)
	}
}

// TestTLS_DefaultServerNameIsTarget pins the "empty ServerName means Target"
// rule with an IP SAN, so no DNS resolution is involved.
func TestTLS_DefaultServerNameIsTarget(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:          ca,
		commonName:  "127.0.0.1",
		ipAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		notBefore:   now.Add(-time.Hour),
		notAfter:    now.Add(24 * time.Hour),
	}))

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		Timeout:      testTimeout,
		Roots:        ca.pool,
	})
	checkTLSClass(t, o, model.ResultOK)
}

func TestTLS_ExpiringSoonFailsMinDays(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: "api.example",
		dnsNames:   []string{"api.example"},
		notBefore:  now.Add(-time.Hour),
		notAfter:   now.Add(5 * 24 * time.Hour),
	}))

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		ServerName:   "api.example",
		MinDays:      14,
		Timeout:      testTimeout,
		RichMetadata: true,
		Roots:        ca.pool,
		Now:          now,
	})
	checkTLSClass(t, o, model.ResultAssertionFailed)
	if !strings.Contains(o.Err, "expires in 5 days") {
		t.Errorf("Err = %q, want it to report 5 days remaining", o.Err)
	}
	if !strings.Contains(o.Err, "minimum 14") {
		t.Errorf("Err = %q, want it to report the 14-day minimum", o.Err)
	}
	// The certificate was available, so the metadata survives the assertion
	// failure and tells the operator the same number.
	if got := o.Metadata["tls_days_remaining"]; got != 5 {
		t.Errorf("tls_days_remaining = %v, want 5", got)
	}
}

func TestTLS_ExpiredCertificateFails(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: "api.example",
		dnsNames:   []string{"api.example"},
		notBefore:  now.Add(-48 * time.Hour),
		notAfter:   now.Add(-time.Hour),
	}))

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		ServerName:   "api.example",
		Timeout:      testTimeout,
		RichMetadata: true,
		Roots:        ca.pool,
	})
	checkTLSClass(t, o, model.ResultAssertionFailed)
	if !strings.Contains(o.Err, "expired") {
		t.Errorf("Err = %q, want it to mention expiry", o.Err)
	}
	// No verified peer certificate exists, so no metadata may be reported.
	if len(o.Metadata) != 0 {
		t.Errorf("Metadata = %v, want empty when no certificate was accepted", o.Metadata)
	}
}

func TestTLS_UnknownAuthorityFails(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: "api.example",
		dnsNames:   []string{"api.example"},
		notBefore:  now.Add(-time.Hour),
		notAfter:   now.Add(24 * time.Hour),
	}))

	// No Roots injection: the system store does not trust the test CA.
	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		ServerName:   "api.example",
		Timeout:      testTimeout,
	})
	checkTLSClass(t, o, model.ResultAssertionFailed)
	if !strings.Contains(o.Err, "unknown certificate authority") {
		t.Errorf("Err = %q, want it to name the unknown authority", o.Err)
	}
}

func TestTLS_HostnameMismatchFails(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: "wrong.example",
		dnsNames:   []string{"wrong.example"},
		notBefore:  now.Add(-time.Hour),
		notAfter:   now.Add(24 * time.Hour),
	}))

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		ServerName:   "api.example",
		Timeout:      testTimeout,
		Roots:        ca.pool,
	})
	checkTLSClass(t, o, model.ResultAssertionFailed)
	if !strings.Contains(o.Err, "hostname mismatch") {
		t.Errorf("Err = %q, want it to report a hostname mismatch", o.Err)
	}
}

func TestTLS_ConnectionRefusedIsUnreachable(t *testing.T) {
	// Reserve and release a port so nothing is listening on it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	host, port := tcpAddr(t, ln)
	ln.Close()

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		Timeout:      testTimeout,
	})
	checkTLSClass(t, o, model.ResultUnreachable)
	if o.Err == "" {
		t.Error("Err is empty; an unreachable target must explain itself")
	}
}

// silentServer accepts TCP connections and then never writes a byte, so the TLS
// client blocks in the handshake until its deadline fires.
func silentServer(t *testing.T) (host string, port int) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	var mu sync.Mutex
	var held []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range held {
			conn.Close()
		}
	})

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()

	return tcpAddr(t, ln)
}

func TestTLS_DeadlineIsTimeout(t *testing.T) {
	host, port := silentServer(t)

	t.Run("check timeout", func(t *testing.T) {
		start := time.Now()
		o := TLS(context.Background(), TLSCheck{
			AllowPrivate: true,
			Target:       host,
			Port:         port,
			Timeout:      200 * time.Millisecond,
		})
		elapsed := time.Since(start)
		checkTLSClass(t, o, model.ResultTimeout)
		if elapsed > testTimeout {
			t.Fatalf("check took %s; a timeout must return promptly", elapsed)
		}
	})

	t.Run("caller cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		start := time.Now()
		o := TLS(ctx, TLSCheck{AllowPrivate: true, Target: host, Port: port, Timeout: 5 * time.Second})
		elapsed := time.Since(start)
		checkTLSClass(t, o, model.ResultTimeout)
		if elapsed > testTimeout {
			t.Fatalf("check took %s; a cancelled context must return promptly", elapsed)
		}
	})
}

func TestTLS_ConfigError(t *testing.T) {
	cases := []struct {
		name string
		c    TLSCheck
	}{
		{"empty target", TLSCheck{Target: "", Port: 443, Timeout: testTimeout}},
		{"blank target", TLSCheck{Target: "   ", Port: 443, Timeout: testTimeout}},
		{"host and port mixed", TLSCheck{Target: "example.com:443", Port: 443, Timeout: testTimeout}},
		{"port zero", TLSCheck{Target: "127.0.0.1", Port: 0, Timeout: testTimeout}},
		{"negative port", TLSCheck{Target: "127.0.0.1", Port: -1, Timeout: testTimeout}},
		{"port too large", TLSCheck{Target: "127.0.0.1", Port: 65536, Timeout: testTimeout}},
		{"negative min days", TLSCheck{Target: "127.0.0.1", Port: 443, MinDays: -1, Timeout: testTimeout}},
		{"negative timeout", TLSCheck{Target: "127.0.0.1", Port: 443, Timeout: -time.Second}},
		{"option-shaped target", TLSCheck{Target: "-api.example", Port: 443, Timeout: testTimeout}},
		{"at-shaped target", TLSCheck{Target: "@api.example", Port: 443, Timeout: testTimeout}},
		{"blank server name", TLSCheck{Target: "127.0.0.1", Port: 443, ServerName: "   ", Timeout: testTimeout}},
		{"server name with scheme", TLSCheck{Target: "127.0.0.1", Port: 443, ServerName: "https://api.example", Timeout: testTimeout}},
		{"server name with port", TLSCheck{Target: "127.0.0.1", Port: 443, ServerName: "api.example:443", Timeout: testTimeout}},
		{"server name with whitespace", TLSCheck{Target: "127.0.0.1", Port: 443, ServerName: "api example", Timeout: testTimeout}},
		{"server name too long", TLSCheck{Target: "127.0.0.1", Port: 443, ServerName: strings.Repeat("a", maxTLSServerNameLen+1), Timeout: testTimeout}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := TLS(context.Background(), tc.c)
			checkTLSClass(t, o, model.ResultConfigError)
			if o.Err == "" {
				t.Error("Err is empty; a config error must explain itself")
			}
			if o.Latency != 0 {
				t.Errorf("Latency = %s, want 0 when no connection was attempted", o.Latency)
			}
		})
	}
}

func TestTLS_MetadataDisabled(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: "api.example",
		dnsNames:   []string{"api.example"},
		notBefore:  now.Add(-time.Hour),
		notAfter:   now.Add(24 * time.Hour),
	}))

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		ServerName:   "api.example",
		Timeout:      testTimeout,
		Roots:        ca.pool,
	})
	checkTLSClass(t, o, model.ResultOK)
	if len(o.Metadata) != 0 {
		t.Errorf("Metadata = %v, want empty when RichMetadata is off", o.Metadata)
	}
}

func TestTLS_MetadataStaysUnderByteLimit(t *testing.T) {
	// A hostile certificate: a 4 KiB common name for both subject and issuer,
	// and 64 SANs of 255 bytes each.
	huge := strings.Repeat("c", 4000)
	ca := newTestCA(t, huge)
	now := time.Now().UTC().Truncate(time.Second)

	names := make([]string, 64)
	for i := range names {
		names[i] = fmt.Sprintf("%s%d.example", strings.Repeat("d", 240), i)
	}

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: huge,
		dnsNames:   names,
		notBefore:  now.Add(-time.Hour),
		notAfter:   now.Add(24 * time.Hour),
	}))

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		ServerName:   names[0],
		Timeout:      testTimeout,
		RichMetadata: true,
		Roots:        ca.pool,
	})
	checkTLSClass(t, o, model.ResultOK)

	encoded, err := json.Marshal(o.Metadata)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if len(encoded) >= tlsMetadataTotalLimit {
		t.Fatalf("metadata is %d bytes, want < %d", len(encoded), tlsMetadataTotalLimit)
	}

	if got := len(metadataString(t, o.Metadata, "tls_subject")); got > tlsSubjectLimit {
		t.Errorf("tls_subject is %d bytes, want at most %d", got, tlsSubjectLimit)
	}
	if got := len(metadataString(t, o.Metadata, "tls_issuer")); got > tlsIssuerLimit {
		t.Errorf("tls_issuer is %d bytes, want at most %d", got, tlsIssuerLimit)
	}
	sans, ok := o.Metadata["tls_dns_names"].([]string)
	if !ok {
		t.Fatalf("tls_dns_names = %v (%T), want []string",
			o.Metadata["tls_dns_names"], o.Metadata["tls_dns_names"])
	}
	if len(sans) > tlsMetadataNameLimit {
		t.Errorf("tls_dns_names has %d entries, want at most %d", len(sans), tlsMetadataNameLimit)
	}
	for i, name := range sans {
		if len(name) > tlsNameLimit {
			t.Errorf("tls_dns_names[%d] is %d bytes, want at most %d", i, len(name), tlsNameLimit)
		}
	}
}

func TestTLS_NowInjectionDrivesDaysRemaining(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: "api.example",
		dnsNames:   []string{"api.example"},
		notBefore:  now.Add(-time.Hour),
		notAfter:   now.Add(30 * 24 * time.Hour),
	}))

	cases := []struct {
		name string
		now  time.Time
		want int
	}{
		{"today", now, 30},
		{"ten days later", now.Add(10 * 24 * time.Hour), 20},
		{"just before expiry", now.Add(30*24*time.Hour - time.Hour), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := TLS(context.Background(), TLSCheck{
				AllowPrivate: true,
				Target:       host,
				Port:         port,
				ServerName:   "api.example",
				Timeout:      testTimeout,
				RichMetadata: true,
				Roots:        ca.pool,
				Now:          tc.now,
			})
			checkTLSClass(t, o, model.ResultOK)
			if got := o.Metadata["tls_days_remaining"]; got != tc.want {
				t.Errorf("tls_days_remaining = %v, want %d", got, tc.want)
			}
		})
	}
}

// TestTLS_MinDaysBoundary pins the comparison: exactly min_days passes and
// min_days+1 fails, with the injected clock and a known NotAfter.
func TestTLS_MinDaysBoundary(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: "api.example",
		dnsNames:   []string{"api.example"},
		notBefore:  now.Add(-time.Hour),
		notAfter:   now.Add(10 * 24 * time.Hour),
	}))

	check := func(t *testing.T, minDays int) Outcome {
		t.Helper()
		return TLS(context.Background(), TLSCheck{
			AllowPrivate: true,
			Target:       host,
			Port:         port,
			ServerName:   "api.example",
			MinDays:      minDays,
			Timeout:      testTimeout,
			RichMetadata: true,
			Roots:        ca.pool,
			Now:          now,
		})
	}

	t.Run("exactly min_days passes", func(t *testing.T) {
		o := check(t, 10)
		checkTLSClass(t, o, model.ResultOK)
		if got := o.Metadata["tls_days_remaining"]; got != 10 {
			t.Errorf("tls_days_remaining = %v, want 10", got)
		}
	})

	t.Run("one day under min_days fails", func(t *testing.T) {
		o := check(t, 11)
		checkTLSClass(t, o, model.ResultAssertionFailed)
		if !strings.Contains(o.Err, "expires in 10 days (minimum 11)") {
			t.Errorf("Err = %q, want the 10-over-11 days boundary message", o.Err)
		}
	})

	t.Run("zero min_days accepts a valid certificate", func(t *testing.T) {
		checkTLSClass(t, check(t, 0), model.ResultOK)
	})
}

// TestTLS_CertificateWithoutSANsFailsHostname pins that the Common Name alone
// does not satisfy hostname verification: modern Go ignores it.
func TestTLS_CertificateWithoutSANsFailsHostname(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:         ca,
		commonName: "api.example",
		// No DNSNames and no IPAddresses.
		notBefore: now.Add(-time.Hour),
		notAfter:  now.Add(24 * time.Hour),
	}))

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		ServerName:   "api.example",
		Timeout:      testTimeout,
		Roots:        ca.pool,
	})
	checkTLSClass(t, o, model.ResultAssertionFailed)
	if !strings.Contains(o.Err, "hostname mismatch") {
		t.Errorf("Err = %q, want a hostname mismatch", o.Err)
	}
}

// TestTLS_IPv6Loopback runs the whole check over ::1, skipping when the host
// has no IPv6 loopback.
func TestTLS_IPv6Loopback(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is unavailable: %v", err)
	}

	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)
	host, port := serveTLS(t, ln, mintLeaf(t, leafOptions{
		ca:          ca,
		commonName:  "::1",
		ipAddresses: []net.IP{net.ParseIP("::1")},
		notBefore:   now.Add(-time.Hour),
		notAfter:    now.Add(24 * time.Hour),
	}))
	if host != "::1" {
		t.Fatalf("listener host = %q, want ::1", host)
	}

	// ServerName is empty, so it defaults to the bracketed-free IPv6 target.
	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		Timeout:      testTimeout,
		Roots:        ca.pool,
	})
	checkTLSClass(t, o, model.ResultOK)
}

// TestTLS_NonTLSPeerIsAssertionFailure pins the classification order: a peer
// that answers with a non-TLS record is a failed handshake, not unreachable,
// even though the error also matches the generic network classifier.
func TestTLS_NonTLSPeerIsAssertionFailure(t *testing.T) {
	host, port := garbageServer(t, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		Timeout:      testTimeout,
	})
	checkTLSClass(t, o, model.ResultAssertionFailed)
	if !strings.Contains(o.Err, "handshake") {
		t.Errorf("Err = %q, want a TLS handshake failure", o.Err)
	}
}

// TestTLSError_SystemRootsIsConfigError pins that an unusable trust store is
// an environment fault, typed or text-only, and never a verification failure.
func TestTLSError_SystemRootsIsConfigError(t *testing.T) {
	wrapped := &tls.CertificateVerificationError{Err: x509.SystemRootsError{}}
	if got := classifyTLSError(wrapped); got != model.ResultConfigError {
		t.Errorf("classify(wrapped system roots) = %q, want %q", got, model.ResultConfigError)
	}

	textOnly := errors.New("tls: failed to verify certificate: x509: failed to load system roots and no roots provided")
	if got := classifyTLSError(textOnly); got != model.ResultConfigError {
		t.Errorf("classify(text system roots) = %q, want %q", got, model.ResultConfigError)
	}
	if isTLSVerificationError(textOnly) {
		t.Error("system-roots text must not count as a verification failure")
	}
	if isTLSVerificationError(wrapped) {
		t.Error("a wrapped system-roots error must not count as a verification failure")
	}
	if got := tlsDiagnostic(wrapped); !strings.Contains(got, "system certificate roots are unusable") {
		t.Errorf("diagnostic = %q, want it to name unusable system roots", got)
	}
}

// TestTLS_ServerAlertIsAssertionFailure makes a real server abort the handshake
// with an alert: it requires a client certificate and the check presents none.
// The alert arrives inside a *net.OpError, which the generic network classifier
// would otherwise report as unreachable.
func TestTLS_ServerAlertIsAssertionFailure(t *testing.T) {
	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)

	host, port := startTLSConfigServer(t, &tls.Config{
		Certificates: []tls.Certificate{mintLeaf(t, leafOptions{
			ca:         ca,
			commonName: "api.example",
			dnsNames:   []string{"api.example"},
			notBefore:  now.Add(-time.Hour),
			notAfter:   now.Add(24 * time.Hour),
		})},
		ClientAuth: tls.RequireAnyClientCert,
		// TLS 1.2 makes the client wait for the server's Finished, so the
		// server's rejection alert arrives during the handshake. Under TLS 1.3
		// the client considers the handshake complete before the server sees
		// the empty certificate, and the alert would sit unread on a check
		// that deliberately reads nothing after the handshake.
		MaxVersion: tls.VersionTLS12,
	})

	// Probe once to learn whether this runtime surfaces the server's
	// certificate_required alert. A remote alert is a *net.OpError whose inner
	// error is the unexported alert type, so its "tls:" text is the portable
	// signal. Skip only when no alert can be observed at all.
	probeDialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: testTimeout},
		Config:    &tls.Config{InsecureSkipVerify: true}, // probe only; never the check
	}
	probe, err := probeDialer.DialContext(context.Background(), "tcp",
		net.JoinHostPort(host, strconv.Itoa(port)))
	if err == nil {
		probe.Close()
		t.Skip("server completed the handshake without a client certificate")
	}
	var alertErr tls.AlertError
	if !errors.As(err, &alertErr) && !strings.Contains(err.Error(), "tls:") {
		t.Skipf("runtime did not surface a TLS alert: %v", err)
	}

	o := TLS(context.Background(), TLSCheck{
		AllowPrivate: true,
		Target:       host,
		Port:         port,
		ServerName:   "api.example",
		Timeout:      testTimeout,
		Roots:        ca.pool,
	})
	checkTLSClass(t, o, model.ResultAssertionFailed)
	t.Logf("server alert diagnostic: %s", o.Err)
	if !strings.Contains(o.Err, "TLS handshake failed") {
		t.Errorf("Err = %q, want the TLS handshake-failure diagnostic", o.Err)
	}
	if len(o.Err) > maxErrLen {
		t.Errorf("Err is %d bytes, want at most %d", len(o.Err), maxErrLen)
	}
}

// TestTLSError_AlertIsAssertionFailure pins the tls.AlertError branch directly.
// The standard library wraps alerts received over TCP in a *net.OpError around
// an unexported type, so no real TCP peer yields a tls.AlertError; QUIC does.
// This synthetic error proves the branch is evaluated before the generic
// network classifier, whichever runtime path produced it.
func TestTLSError_AlertIsAssertionFailure(t *testing.T) {
	// 116 is alertCertificateRequired.
	err := &net.OpError{Op: "remote error", Err: tls.AlertError(116)}
	if got := classifyTLSError(err); got != model.ResultAssertionFailed {
		t.Errorf("classify(remote alert) = %q, want %q", got, model.ResultAssertionFailed)
	}
	if !isTLSProtocolFailure(err) {
		t.Error("isTLSProtocolFailure(remote alert) = false, want true")
	}
	if got := tlsDiagnostic(err); !strings.Contains(got, "TLS handshake failed") {
		t.Errorf("diagnostic = %q, want it to name a TLS handshake failure", got)
	}
}

// privateTLSFixture mints a CA and a loopback TLS server whose certificate is
// valid for 127.0.0.1, so the blocked and allowed cases differ only in
// allow_private.
func privateTLSFixture(t *testing.T) (*testCA, string, int, time.Time) {
	t.Helper()

	ca := newTestCA(t, "risu-test-ca")
	now := time.Now().UTC().Truncate(time.Second)
	host, port := startTLSServer(t, mintLeaf(t, leafOptions{
		ca:          ca,
		commonName:  "loopback.example",
		ipAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		notBefore:   now.Add(-time.Hour),
		notAfter:    now.Add(365 * 24 * time.Hour),
	}))
	return ca, host, port, now
}

// TestTLS_PrivateTargetBlocked pins the private-address policy at the TLS
// checker boundary: the handshake must never start against a blocked address.
func TestTLS_PrivateTargetBlocked(t *testing.T) {
	ca, host, port, now := privateTLSFixture(t)

	o := TLS(context.Background(), TLSCheck{
		Target:       host,
		Port:         port,
		Timeout:      testTimeout,
		Roots:        ca.pool,
		Now:          now,
		AllowPrivate: false,
	})
	checkTLSClass(t, o, model.ResultConfigError)
	if !strings.Contains(o.Err, "blocked private address") {
		t.Errorf("Err = %q, want it to contain %q", o.Err, "blocked private address")
	}
}

// TestTLS_PrivateTargetAllowed proves the opt-in completes the verified
// handshake.
func TestTLS_PrivateTargetAllowed(t *testing.T) {
	ca, host, port, now := privateTLSFixture(t)

	o := TLS(context.Background(), TLSCheck{
		Target:       host,
		Port:         port,
		Timeout:      testTimeout,
		Roots:        ca.pool,
		Now:          now,
		AllowPrivate: true,
	})
	checkTLSClass(t, o, model.ResultOK)
	if o.Err != "" {
		t.Errorf("Err = %q, want empty when allow_private is true", o.Err)
	}
}
