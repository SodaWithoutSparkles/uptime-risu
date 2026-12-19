// Phase 22 tests for the redirect/transport diagnostic redaction rule.
//
// net/http parses the Location header before CheckRedirect runs, and its parse
// error quotes the header verbatim. A redirect target can be a signed URL, so
// the checker must never build Outcome.Err from a transport error: every
// client.Do failure is reported as one of a fixed set of categories.
package check

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestHTTP_MalformedLocationDiagnosticIsFixed pins the blocker found in review:
// a malformed Location header is parsed by net/http before CheckRedirect, and
// its error quotes the full header. The header may be a signed URL, so the
// diagnostic must be fixed text that names neither the target nor the secret.
func TestHTTP_MalformedLocationDiagnosticIsFixed(t *testing.T) {
	const (
		secret   = "SEKRIT"
		password = "sekrit"
	)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://user:"+password+"@exa mple.com/%zz?token="+secret)
		w.WriteHeader(http.StatusFound)
	}))
	defer origin.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate:    true,
		URL:             origin.URL,
		FollowRedirects: true,
		MaxRedirects:    10,
		Timeout:         testTimeout,
	})

	checkClass(t, o, model.ResultInternalError)
	if o.Err != "request failed" {
		t.Errorf("Err = %q, want the fixed diagnostic %q", o.Err, "request failed")
	}
	for _, leak := range []string{secret, password, "exa mple.com", "example.com", "%zz", "Location", "user:", "token="} {
		if strings.Contains(o.Err, leak) {
			t.Errorf("Err = %q leaks %q from the malformed Location header", o.Err, leak)
		}
	}
}

// TestHTTP_BodyReadFailureAfterRedirectIsFixed pins the last leak found in
// review: after a redirect, a body read error names the hop's socket, and the
// configured-URL redaction only knows the configured URL. The diagnostic must be
// a fixed category with no address, port or transport text.
//
// The second handler promises more bytes than it sends and resets the
// connection, so the bounded body read fails on a live connection rather than on
// a parse error.
func TestHTTP_BodyReadFailureAfterRedirectIsFixed(t *testing.T) {
	var bodyHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/body", http.StatusFound)
			return
		}
		bodyHits.Add(1)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		// Advertise a longer body than is sent, flush the prefix, then reset the
		// connection so the client's remaining read fails with a socket error.
		buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 128\r\n\r\npartial")
		buf.Flush()
		time.Sleep(20 * time.Millisecond)
		if tcp, ok := conn.(*net.TCPConn); ok {
			tcp.SetLinger(0)
		}
		conn.Close()
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate:    true,
		URL:             srv.URL + "/redirect",
		FollowRedirects: true,
		MaxRedirects:    10,
		ExpectBody:      "partial",
		Timeout:         testTimeout,
	})

	if got := bodyHits.Load(); got != 1 {
		t.Fatalf("body handler saw %d requests, want 1 after the redirect", got)
	}
	checkClass(t, o, model.ResultUnreachable)
	// A reset gives "connection reset"; a clean early close gives "request
	// failed". Both are fixed categories; the raw socket text is never reported.
	if o.Err != "request failed" && o.Err != "connection reset" {
		t.Errorf("Err = %q, want a fixed category (%q or %q)", o.Err, "request failed", "connection reset")
	}
	hostPort := strings.TrimPrefix(srv.URL, "http://")
	for _, leak := range []string{hostPort, "127.0.0.1", "read tcp", "->", "partial"} {
		if strings.Contains(o.Err, leak) {
			t.Errorf("Err = %q leaks %q from the failed body read", o.Err, leak)
		}
	}
}

// TestHTTP_CrossOriginRedirectDiagnosticIsFixed pins the existing refusal in
// the same terms: a valid cross-origin Location on a credentialed request is
// refused with fixed text, so the signed redirect target never reaches the
// diagnostic.
func TestHTTP_CrossOriginRedirectDiagnosticIsFixed(t *testing.T) {
	const secret = "SEKRIT"
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/signed?token="+secret, http.StatusFound)
	}))
	defer origin.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate:    true,
		URL:             origin.URL,
		Headers:         map[string]string{"Authorization": "Bearer " + secret},
		FollowRedirects: true,
		MaxRedirects:    10,
		Timeout:         testTimeout,
	})

	checkClass(t, o, model.ResultAssertionFailed)
	if o.Err != "cross-origin redirect refused" {
		t.Errorf("Err = %q, want the fixed diagnostic %q", o.Err, "cross-origin redirect refused")
	}
	for _, leak := range []string{secret, target.URL, "127.0.0.1", "/signed", "token="} {
		if strings.Contains(o.Err, leak) {
			t.Errorf("Err = %q leaks %q from the refused redirect", o.Err, leak)
		}
	}
}

// TestHTTP_UndialableRedirectTargetDiagnosticIsFixed pins the same rule for a
// valid but undialable Location: the *url.Error wraps a net error whose message
// names the host and port, so the diagnostic carries only the fixed category.
// The class still comes from classify(err), which inspects the original error.
func TestHTTP_UndialableRedirectTargetDiagnosticIsFixed(t *testing.T) {
	// Reserve and release a loopback port so the redirect target is syntactically
	// valid but refuses the connection.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+addr+"/next", http.StatusFound)
	}))
	defer origin.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate:    true,
		URL:             origin.URL,
		FollowRedirects: true,
		MaxRedirects:    10,
		Timeout:         testTimeout,
	})

	checkClass(t, o, model.ResultUnreachable)
	if o.Err != "connection refused" {
		t.Errorf("Err = %q, want the fixed diagnostic %q", o.Err, "connection refused")
	}
	for _, leak := range []string{addr, "127.0.0.1"} {
		if strings.Contains(o.Err, leak) {
			t.Errorf("Err = %q leaks %q from the undialable redirect target", o.Err, leak)
		}
	}
}
