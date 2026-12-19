// Unit tests for the HTTP checker.
//
// Every expectation is a transcription of docs/development/spec.md §5.2 (HTTP/HTTPS
// fields), §5.4.3 (execution errors are DOWN; result_class is a diagnostic) and
// §3.1 (bounded concurrency, deadlines, response-body limits), matching the
// Phase 1 action plan's "check" contract.
package check

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// testTimeout keeps a failing check from hanging the test binary.
const testTimeout = 2 * time.Second

// checkClass asserts the class and the OK invariant (OK iff class is ok).
func checkClass(t *testing.T, o Outcome, want model.ResultClass) {
	t.Helper()
	if o.Class != want {
		t.Fatalf("Class = %q, want %q (err %q)", o.Class, want, o.Err)
	}
	if wantOK := want == model.ResultOK; o.OK != wantOK {
		t.Fatalf("OK = %v with class %q, want %v", o.OK, want, wantOK)
	}
	if o.Metadata == nil {
		t.Fatalf("Metadata is nil; Phase 1 must expose an empty map")
	}
	if len(o.Metadata) != 0 {
		t.Fatalf("Metadata = %v, want empty in Phase 1", o.Metadata)
	}
}

func TestHTTP_OK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello, world")
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		ExpectStatus: []Range{{200, 200}},
		ExpectBody:   "hello",
		Timeout:      testTimeout,
	})
	checkClass(t, o, model.ResultOK)
	if o.Err != "" {
		t.Errorf("Err = %q, want empty on success", o.Err)
	}
	if o.Latency <= 0 {
		t.Errorf("Latency = %s, want > 0", o.Latency)
	}
}

func TestHTTP_MethodAndHeaders(t *testing.T) {
	got := make(chan [2]string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- [2]string{r.Method, r.Header.Get("X-Probe")}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		Method:       http.MethodPost,
		Headers:      map[string]string{"X-Probe": "yes"},
		ExpectStatus: []Range{{204, 204}},
		Timeout:      testTimeout,
	})
	checkClass(t, o, model.ResultOK)

	g := <-got
	if g[0] != http.MethodPost {
		t.Errorf("method = %q, want POST", g[0])
	}
	if g[1] != "yes" {
		t.Errorf("X-Probe header = %q, want %q", g[1], "yes")
	}
}

func TestHTTP_VirtualHost(t *testing.T) {
	var (
		mu        sync.Mutex
		gotPaths  []string
		gotHosts  []string
		otherHits int
	)
	reset := func() {
		mu.Lock()
		gotPaths = nil
		gotHosts = nil
		otherHits = 0
		mu.Unlock()
	}
	snapshot := func() (paths, hosts []string, other int) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), gotPaths...), append([]string(nil), gotHosts...), otherHits
	}

	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		otherHits++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer otherSrv.Close()

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	record := func(r *http.Request) {
		mu.Lock()
		gotPaths = append(gotPaths, r.URL.Path)
		gotHosts = append(gotHosts, r.Host)
		mu.Unlock()
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		if r.URL.Path != "/" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		http.Redirect(w, r, srv.URL+"/health", http.StatusFound)
	})
	mux.HandleFunc("/rel", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Location", "/health")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/cross", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		http.Redirect(w, r, otherSrv.URL+"/health", http.StatusFound)
	})
	mux.HandleFunc("/to-vhost", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		http.Redirect(w, r, "http://"+r.Host+"/health", http.StatusFound)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusNoContent)
	})

	urlHost := strings.TrimPrefix(srv.URL, "http://")
	redirectCases := []struct {
		name     string
		url      string
		headers  map[string]string
		wantPath string
		wantHost string
	}{
		{
			name:     "lowercase host with absolute redirect",
			url:      srv.URL,
			headers:  map[string]string{"host": "service.example"},
			wantPath: "/",
			wantHost: "service.example",
		},
		{
			name:     "canonical Host casing",
			url:      srv.URL,
			headers:  map[string]string{"Host": "service.example"},
			wantPath: "/",
			wantHost: "service.example",
		},
		{
			name:     "relative redirect",
			url:      srv.URL + "/rel",
			headers:  map[string]string{"Host": "service.example"},
			wantPath: "/rel",
			wantHost: "service.example",
		},
		{
			name:     "Host with custom port",
			url:      srv.URL,
			headers:  map[string]string{"Host": "service.example:8443"},
			wantPath: "/",
			wantHost: "service.example:8443",
		},
		{
			name:     "trailing dot FQDN",
			url:      srv.URL,
			headers:  map[string]string{"Host": "service.example."},
			wantPath: "/",
			wantHost: "service.example.",
		},
		{
			name:     "label length 63",
			url:      srv.URL,
			headers:  map[string]string{"Host": strings.Repeat("a", 63) + ".example"},
			wantPath: "/",
			wantHost: strings.Repeat("a", 63) + ".example",
		},
		{
			name:     "hostname length 253",
			url:      srv.URL,
			headers:  map[string]string{"Host": strings.Repeat("a.", 126) + "a"},
			wantPath: "/",
			wantHost: strings.Repeat("a.", 126) + "a",
		},
		{
			name:     "hostname length 254 with trailing dot",
			url:      srv.URL,
			headers:  map[string]string{"Host": strings.Repeat("a.", 126) + "a."},
			wantPath: "/",
			wantHost: strings.Repeat("a.", 126) + "a.",
		},
		{
			name:     "unspecified IPv4",
			url:      srv.URL,
			headers:  map[string]string{"Host": "0.0.0.0"},
			wantPath: "/",
			wantHost: "0.0.0.0",
		},
		{
			name:     "uppercase bracketed IPv6",
			url:      srv.URL,
			headers:  map[string]string{"Host": "[2001:DB8::1]"},
			wantPath: "/",
			wantHost: "[2001:DB8::1]",
		},
		{
			name:     "empty Host uses URL host",
			url:      srv.URL,
			headers:  map[string]string{"Host": ""},
			wantPath: "/",
			wantHost: urlHost,
		},
	}
	for _, tc := range redirectCases {
		t.Run(tc.name, func(t *testing.T) {
			reset()
			out := HTTP(t.Context(), HTTPCheck{
				URL:             tc.url,
				AllowPrivate:    true,
				Timeout:         testTimeout,
				Headers:         tc.headers,
				FollowRedirects: true,
				MaxRedirects:    1,
			})
			checkClass(t, out, model.ResultOK)
			paths, hosts, _ := snapshot()
			if len(paths) != 2 || paths[0] != tc.wantPath || paths[1] != "/health" {
				t.Fatalf("paths = %v, want [%s /health]", paths, tc.wantPath)
			}
			if len(hosts) != 2 || hosts[0] != tc.wantHost || hosts[1] != tc.wantHost {
				t.Fatalf("hosts = %v, want [%s %s]", hosts, tc.wantHost, tc.wantHost)
			}
		})
	}

	t.Run("invalid Host", func(t *testing.T) {
		for _, bad := range []string{
			"service.example ",
			" service.example",
			"   ",
			"service.example/path",
			"service.example:0",
			"service.example:00080",
			"service.example:65536",
			"service.example:999999999999999999999",
			"service.example:",
			":8080",
			"[127.0.0.1]",
			"[::ffff:127.0.0.1]",
			"[::ffff:7f00:1]",
			"[fe80::1%eth0]",
			"::1",
			"-",
			"-foo.example",
			"foo-.example",
			"foo.-.bar",
			".service.example",
			"a..b.example",
			"service.example..",
			".",
			"127.0.0.1.",
			"0.0.0.0.",
			"127.0.0.1.:8080",
			"127.1",
			"127.0.1",
			"2130706433",
			"999.999.999",
			"1.2.3.4.5",
			"256.256.256.256",
			"127.0.0.01",
			"01.02.03.04",
			"service.example\r\nX-Injected: 1",
			strings.Repeat("a", 64) + ".example",
			strings.Repeat("a.", 126) + "aa",
			strings.Repeat("a.", 126) + "aa.",
			"café.example",
		} {
			reset()
			out := HTTP(t.Context(), HTTPCheck{
				URL:          srv.URL,
				AllowPrivate: true,
				Timeout:      testTimeout,
				Headers:      map[string]string{"Host": bad},
			})
			checkClass(t, out, model.ResultConfigError)
			if out.Err != "invalid Host header" {
				t.Errorf("Host %q: Err = %q, want %q", bad, out.Err, "invalid Host header")
			}
			if paths, _, _ := snapshot(); len(paths) != 0 {
				t.Errorf("Host %q: expected no requests sent, got paths %v", bad, paths)
			}
		}
	})

	t.Run("duplicate Host headers", func(t *testing.T) {
		cases := []struct {
			name    string
			headers map[string]string
			wantErr string
		}{
			{
				name:    "host and Host",
				headers: map[string]string{"host": "service.example", "Host": "other.example"},
				wantErr: "duplicate Host header",
			},
			{
				name:    "HOST and Host",
				headers: map[string]string{"HOST": "service.example", "Host": "other.example"},
				wantErr: "duplicate Host header",
			},
			{
				name:    "HOST and host",
				headers: map[string]string{"HOST": "service.example", "host": "other.example"},
				wantErr: "duplicate Host header",
			},
			{
				name:    "valid Host before invalid host",
				headers: map[string]string{"Host": "service.example", "host": "service.example/path"},
				wantErr: "duplicate Host header",
			},
			{
				name:    "invalid Host before valid host",
				headers: map[string]string{"Host": "service.example/path", "host": "service.example"},
				wantErr: "invalid Host header",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				reset()
				out := HTTP(t.Context(), HTTPCheck{
					URL:          srv.URL,
					AllowPrivate: true,
					Timeout:      testTimeout,
					Headers:      tc.headers,
				})
				checkClass(t, out, model.ResultConfigError)
				if out.Err != tc.wantErr {
					t.Errorf("Err = %q, want %q", out.Err, tc.wantErr)
				}
				if paths, _, _ := snapshot(); len(paths) != 0 {
					t.Errorf("expected no requests sent, got paths %v", paths)
				}
			})
		}
	})

	t.Run("cross-origin redirect refused when only Host is set", func(t *testing.T) {
		reset()
		out := HTTP(t.Context(), HTTPCheck{
			URL:             srv.URL + "/cross",
			AllowPrivate:    true,
			Timeout:         testTimeout,
			Headers:         map[string]string{"Host": "service.example"},
			FollowRedirects: true,
			MaxRedirects:    1,
		})
		checkClass(t, out, model.ResultAssertionFailed)
		if out.Err != "cross-origin redirect refused" {
			t.Errorf("Err = %q, want %q", out.Err, "cross-origin redirect refused")
		}
		paths, hosts, other := snapshot()
		if len(paths) != 1 || paths[0] != "/cross" || len(hosts) != 1 || hosts[0] != "service.example" {
			t.Errorf("origin hits = paths:%v hosts:%v, want [/cross] [service.example]", paths, hosts)
		}
		if other != 0 {
			t.Errorf("cross-origin server received %d hits, want 0", other)
		}
	})

	t.Run("cross-origin redirect refused when Host is empty", func(t *testing.T) {
		reset()
		out := HTTP(t.Context(), HTTPCheck{
			URL:             srv.URL + "/cross",
			AllowPrivate:    true,
			Timeout:         testTimeout,
			Headers:         map[string]string{"Host": ""},
			FollowRedirects: true,
			MaxRedirects:    1,
		})
		checkClass(t, out, model.ResultAssertionFailed)
		if out.Err != "cross-origin redirect refused" {
			t.Errorf("Err = %q, want %q", out.Err, "cross-origin redirect refused")
		}
		paths, hosts, other := snapshot()
		if len(paths) != 1 || paths[0] != "/cross" || len(hosts) != 1 || hosts[0] != urlHost {
			t.Errorf("origin hits = paths:%v hosts:%v, want [/cross] [%s]", paths, hosts, urlHost)
		}
		if other != 0 {
			t.Errorf("cross-origin server received %d hits, want 0", other)
		}
	})

	t.Run("redirect to Host value refused as cross-origin", func(t *testing.T) {
		reset()
		out := HTTP(t.Context(), HTTPCheck{
			URL:             srv.URL + "/to-vhost",
			AllowPrivate:    true,
			Timeout:         testTimeout,
			Headers:         map[string]string{"Host": "service.example"},
			FollowRedirects: true,
			MaxRedirects:    1,
		})
		checkClass(t, out, model.ResultAssertionFailed)
		if out.Err != "cross-origin redirect refused" {
			t.Errorf("Err = %q, want %q", out.Err, "cross-origin redirect refused")
		}
		paths, hosts, other := snapshot()
		if len(paths) != 1 || paths[0] != "/to-vhost" || len(hosts) != 1 || hosts[0] != "service.example" {
			t.Errorf("origin hits = paths:%v hosts:%v, want [/to-vhost] [service.example]", paths, hosts)
		}
		if other != 0 {
			t.Errorf("cross-origin server received %d hits, want 0", other)
		}
	})
}

func TestHTTP_StatusAssertionFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		ExpectStatus: []Range{{200, 200}},
		Timeout:      testTimeout,
	})
	checkClass(t, o, model.ResultAssertionFailed)
	if o.Err == "" {
		t.Error("Err is empty; an assertion failure must carry a bounded diagnostic")
	}
}

func TestHTTP_BodyAssertionFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello, world")
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		ExpectBody:   "goodbye",
		Timeout:      testTimeout,
	})
	checkClass(t, o, model.ResultAssertionFailed)
}

// TestHTTP_EmptyExpectStatusMeansAny2xx pins the §5.2 rule: with no
// ExpectStatus the assertion is "any 2xx", so 2xx passes and every other class
// of status is an assertion failure.
func TestHTTP_EmptyExpectStatusMeansAny2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(r.URL.Query().Get("code"))
		w.WriteHeader(code)
	}))
	defer srv.Close()

	cases := []struct {
		code int
		want model.ResultClass
	}{
		{200, model.ResultOK},
		{201, model.ResultOK},
		{204, model.ResultOK},
		{299, model.ResultOK},
		// 300/304 are 3xx that net/http never follows, so the assertion sees
		// the status itself.
		{300, model.ResultAssertionFailed},
		{304, model.ResultAssertionFailed},
		{404, model.ResultAssertionFailed},
		{500, model.ResultAssertionFailed},
	}
	for _, tc := range cases {
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate: true,
			URL:          fmt.Sprintf("%s?code=%d", srv.URL, tc.code),
			Timeout:      testTimeout,
		})
		if o.Class != tc.want {
			t.Errorf("status %d: Class = %q, want %q", tc.code, o.Class, tc.want)
		}
	}
}

func TestHTTP_ConnectionRefusedIsUnreachable(t *testing.T) {
	// Reserve and release a port so nothing is listening on it.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()

	o := HTTP(context.Background(), HTTPCheck{AllowPrivate: true, URL: "http://" + addr, Timeout: testTimeout})
	checkClass(t, o, model.ResultUnreachable)
}

func TestHTTP_TimeoutReturns(t *testing.T) {
	// The handler blocks until the client gives up, so the request context is
	// cancelled when the timeout fires and the server has nothing left to do at
	// shutdown.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	t.Run("client timeout", func(t *testing.T) {
		start := time.Now()
		o := HTTP(context.Background(), HTTPCheck{AllowPrivate: true, URL: srv.URL, Timeout: 100 * time.Millisecond})
		elapsed := time.Since(start)
		checkClass(t, o, model.ResultTimeout)
		if elapsed > testTimeout {
			t.Fatalf("check took %s; a timeout must return promptly", elapsed)
		}
	})

	t.Run("context deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		o := HTTP(ctx, HTTPCheck{AllowPrivate: true, URL: srv.URL, Timeout: 5 * time.Second})
		elapsed := time.Since(start)
		checkClass(t, o, model.ResultTimeout)
		if elapsed > testTimeout {
			t.Fatalf("check took %s; the context deadline must be enforced", elapsed)
		}
	})
}

func TestHTTP_ConfigError(t *testing.T) {
	cases := []struct {
		name string
		c    HTTPCheck
	}{
		{"empty url", HTTPCheck{URL: "", Timeout: testTimeout}},
		{"blank url", HTTPCheck{URL: "   ", Timeout: testTimeout}},
		{"no scheme", HTTPCheck{URL: "example.com", Timeout: testTimeout}},
		{"unsupported scheme", HTTPCheck{URL: "ftp://example.com", Timeout: testTimeout}},
		{"no host", HTTPCheck{URL: "http://", Timeout: testTimeout}},
		{"negative timeout", HTTPCheck{URL: "http://example.com", Timeout: -time.Second}},
		{"negative body limit", HTTPCheck{URL: "http://example.com", BodyLimit: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := HTTP(context.Background(), tc.c)
			checkClass(t, o, model.ResultConfigError)
			if o.Err == "" {
				t.Error("Err is empty; a config error must explain itself")
			}
		})
	}
}

// TestHTTP_BodyLimitScopesTheSearch pins the truncation rule: the body
// assertion is evaluated against the bounded prefix only, and a match beyond
// the bound is not a pass.
func TestHTTP_BodyLimitScopesTheSearch(t *testing.T) {
	body := strings.Repeat("x", 4096) + "NEEDLE" // needle at offset 4096
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}))
	defer srv.Close()

	t.Run("needle beyond the bound fails", func(t *testing.T) {
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate: true,
			URL:          srv.URL,
			ExpectBody:   "NEEDLE",
			BodyLimit:    1024,
			Timeout:      testTimeout,
		})
		checkClass(t, o, model.ResultAssertionFailed)
	})

	t.Run("needle within the bound passes", func(t *testing.T) {
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate: true,
			URL:          srv.URL,
			ExpectBody:   "NEEDLE",
			BodyLimit:    8192,
			Timeout:      testTimeout,
		})
		checkClass(t, o, model.ResultOK)
	})
}

// TestHTTP_BodyLimitTenMegabytes serves a 10 MB body: the default 64 KiB bound
// must keep the search inside the prefix, so a needle at the end is absent.
func TestHTTP_BodyLimitTenMegabytes(t *testing.T) {
	const size = 10 << 20
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.CopyN(w, strings.NewReader(strings.Repeat("a", size)), size)
		io.WriteString(w, "NEEDLE")
	}))
	defer srv.Close()

	start := time.Now()
	o := HTTP(context.Background(), HTTPCheck{AllowPrivate: true, URL: srv.URL, ExpectBody: "NEEDLE", Timeout: 5 * time.Second})
	elapsed := time.Since(start)
	checkClass(t, o, model.ResultAssertionFailed)
	if elapsed > testTimeout {
		t.Fatalf("check took %s; only the bounded prefix should be read", elapsed)
	}

	o = HTTP(context.Background(), HTTPCheck{AllowPrivate: true, URL: srv.URL, ExpectBody: "aaa", Timeout: 5 * time.Second})
	checkClass(t, o, model.ResultOK)
}

// TestHTTP_BodyReadIsBounded proves the read is bounded rather than merely
// short: the server streams forever, so an unbounded read could only end at the
// timeout. A bounded read returns at once with an assertion failure.
func TestHTTP_BodyReadIsBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("ResponseWriter is not a Flusher")
			return
		}
		w.WriteHeader(http.StatusOK)
		chunk := bytes.Repeat([]byte("a"), 4096)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			default:
			}
		}
	}))
	defer srv.Close()

	start := time.Now()
	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		ExpectBody:   "NEEDLE",
		BodyLimit:    1024,
		Timeout:      5 * time.Second,
	})
	elapsed := time.Since(start)
	checkClass(t, o, model.ResultAssertionFailed)
	if elapsed > testTimeout {
		t.Fatalf("check took %s; an unbounded read would only return at the timeout", elapsed)
	}
}

// TestHTTP_BoundedErrorAndLatency pins §5.4.3's bounded diagnostics: a huge
// error body must not leak into Err.
func TestHTTP_BoundedErrorAndLatency(t *testing.T) {
	huge := strings.Repeat("E", 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, huge, http.StatusInternalServerError)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		ExpectStatus: []Range{{200, 200}},
		Timeout:      5 * time.Second,
	})
	checkClass(t, o, model.ResultAssertionFailed)
	if o.Latency <= 0 {
		t.Errorf("Latency = %s, want > 0", o.Latency)
	}
	if len(o.Err) > maxErrLen {
		t.Fatalf("Err has %d bytes, want at most %d", len(o.Err), maxErrLen)
	}
	if strings.Contains(o.Err, "EEEE") {
		t.Fatalf("Err leaked the response body: %q", o.Err)
	}
}

func TestHTTP_TLSCertificateFailureIsUnreachable(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hi")
	}))
	defer srv.Close()

	// The default client does not trust the test server's certificate, so the
	// handshake fails: §5.4.3 groups that as unreachable.
	o := HTTP(context.Background(), HTTPCheck{AllowPrivate: true, URL: srv.URL, Timeout: testTimeout})
	checkClass(t, o, model.ResultUnreachable)
}

func TestHTTP_Concurrent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok:"+r.URL.Query().Get("id"))
	}))
	defer srv.Close()

	const n = 32
	classes := make([]model.ResultClass, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			o := HTTP(context.Background(), HTTPCheck{
				AllowPrivate: true,
				URL:          fmt.Sprintf("%s?id=%d", srv.URL, i),
				ExpectBody:   fmt.Sprintf("ok:%d", i),
				Timeout:      5 * time.Second,
			})
			classes[i] = o.Class
			if o.Class != model.ResultOK {
				errs[i] = errors.New(o.Err)
			}
		}(i)
	}
	wg.Wait()

	for i, c := range classes {
		if c != model.ResultOK {
			t.Errorf("check %d: Class = %q, err %v", i, c, errs[i])
		}
	}
}

func TestBoundedCapsLongDiagnostics(t *testing.T) {
	long := strings.Repeat("x", maxErrLen*2)
	got := bounded(long)
	if len(got) > maxErrLen {
		t.Fatalf("bounded returned %d bytes, want at most %d", len(got), maxErrLen)
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("bounded = %q, want a truncation marker", got)
	}

	// A multi-byte rune straddling the cut must not produce invalid UTF-8.
	mixed := strings.Repeat("x", maxErrLen-2) + strings.Repeat("é", 10)
	if got := bounded(mixed); !utf8.Valid([]byte(got)) {
		t.Errorf("bounded produced invalid UTF-8")
	}
}

// TestHTTP_RequestBody pins §5.2's request-body field: the server must receive
// the configured bytes exactly, for methods that carry a body.
func TestHTTP_RequestBody(t *testing.T) {
	type seen struct {
		method string
		body   string
	}
	got := make(chan seen, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		got <- seen{method: r.Method, body: string(b)}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	for _, method := range []string{http.MethodPost, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			body := `{"probe":"` + method + `","n":42}`
			o := HTTP(context.Background(), HTTPCheck{
				AllowPrivate: true,
				URL:          srv.URL,
				Method:       method,
				Body:         body,
				ExpectStatus: []Range{{http.StatusNoContent, http.StatusNoContent}},
				Timeout:      testTimeout,
			})
			checkClass(t, o, model.ResultOK)

			g := <-got
			if g.method != method {
				t.Errorf("method = %q, want %q", g.method, method)
			}
			if g.body != body {
				t.Errorf("body = %q, want %q", g.body, body)
			}
		})
	}
}

// TestHTTP_EmptyRequestBody asserts that an empty Body sends no bytes rather
// than a non-nil empty reader or a stray Content-Length.
func TestHTTP_EmptyRequestBody(t *testing.T) {
	type seen struct {
		length        int
		contentLength int64
	}
	got := make(chan seen, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		got <- seen{length: len(b), contentLength: r.ContentLength}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate: true,
		URL:          srv.URL,
		Method:       http.MethodPost,
		Body:         "",
		ExpectStatus: []Range{{http.StatusNoContent, http.StatusNoContent}},
		Timeout:      testTimeout,
	})
	checkClass(t, o, model.ResultOK)

	g := <-got
	if g.length != 0 {
		t.Errorf("server read %d body bytes, want 0", g.length)
	}
	if g.contentLength != 0 {
		t.Errorf("Content-Length = %d, want 0", g.contentLength)
	}
}

// TestRedactURL pins the diagnostic-safe URL form: scheme, host and path stay;
// the userinfo password, query and fragment never do.
func TestRedactURL(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "userinfo and query",
			raw:  "https://user:pass@example.com/health?token=SECRET",
			want: "https://user:***@example.com/health",
		},
		{
			name: "query only",
			raw:  "https://example.com/health?token=SECRET&x=1",
			want: "https://example.com/health",
		},
		{
			name: "fragment only",
			raw:  "https://example.com/health#section",
			want: "https://example.com/health",
		},
		{
			name: "IPv6 host",
			raw:  "http://[2001:db8::1]:8080/path?x=1",
			want: "http://[2001:db8::1]:8080/path",
		},
		{
			name: "non-http scheme",
			raw:  "ftp://user:pass@example.com/file?x=1",
			want: "ftp://user:***@example.com/file",
		},
		{
			name: "opaque target",
			raw:  "mailto:user@example.com?subject=SECRET",
			want: "mailto:",
		},
		{
			name: "unparsable with query",
			raw:  "http://[::1?token=SECRET",
			want: "http://[::1",
		},
		{
			name: "unparsable escape with query",
			raw:  "http://example.com/%zz?token=SECRET",
			want: "http://example.com/%zz",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The fallback must never panic, including on malformed input.
			got := redactURL(tc.raw)
			if got != tc.want {
				t.Fatalf("redactURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if strings.Contains(got, "pass") || strings.Contains(got, "SECRET") {
				t.Fatalf("redactURL(%q) = %q still contains a secret", tc.raw, got)
			}
		})
	}
}

// TestHTTP_ErrorRedactsSecrets pins §11.5: the diagnostic of every failure
// path is built from a redacted URL, so a configured password or query token
// never reaches Outcome.Err (and therefore never reaches results.error, the API
// snapshot, or logs).
func TestHTTP_ErrorRedactsSecrets(t *testing.T) {
	const (
		password = "s3cr3t-password"
		token    = "s3cr3t-token"
	)
	assertNoSecrets := func(t *testing.T, errText string) {
		t.Helper()
		for _, secret := range []string{password, token} {
			if strings.Contains(errText, secret) {
				t.Fatalf("Err leaked %q: %q", secret, errText)
			}
		}
	}

	t.Run("connection closed", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer l.Close()

		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				conn.Close()
			}
		}()

		target := fmt.Sprintf("http://user:%s@%s/path?token=%s", password, l.Addr(), token)
		o := HTTP(context.Background(), HTTPCheck{AllowPrivate: true, URL: target, Timeout: testTimeout})
		if o.Class == model.ResultOK {
			t.Fatalf("Class = %q, want a failure against a server that closes the connection", o.Class)
		}
		if o.Err == "" {
			t.Fatal("Err is empty; a failure must carry a diagnostic")
		}
		assertNoSecrets(t, o.Err)
	})

	t.Run("timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer srv.Close()

		target := strings.Replace(srv.URL, "http://", "http://user:"+password+"@", 1) + "?token=" + token
		o := HTTP(context.Background(), HTTPCheck{AllowPrivate: true, URL: target, Timeout: 100 * time.Millisecond})
		checkClass(t, o, model.ResultTimeout)
		assertNoSecrets(t, o.Err)
	})

	t.Run("config error", func(t *testing.T) {
		target := fmt.Sprintf("http://user:%s@example.com/%%zz?token=%s", password, token)
		o := HTTP(context.Background(), HTTPCheck{URL: target, Timeout: testTimeout})
		checkClass(t, o, model.ResultConfigError)
		assertNoSecrets(t, o.Err)
	})
}

// TestHTTP_PrivateTargetBlocked pins the private-address policy at the checker
// boundary: a loopback target with allow_private false is a configuration
// fault, never unreachable, timeout or OK (Phase 1 action plan, checkers table).
func TestHTTP_PrivateTargetBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "private")
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		URL:          srv.URL,
		AllowPrivate: false,
		Timeout:      testTimeout,
	})
	checkClass(t, o, model.ResultConfigError)
	if !strings.Contains(o.Err, "blocked private address") {
		t.Errorf("Err = %q, want it to contain %q", o.Err, "blocked private address")
	}
}

// TestHTTP_PrivateTargetAllowed proves the per-monitor opt-in reaches the HTTP
// checker and restores the ordinary behaviour.
func TestHTTP_PrivateTargetAllowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "private")
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		URL:          srv.URL,
		AllowPrivate: true,
		Timeout:      testTimeout,
	})
	checkClass(t, o, model.ResultOK)
	if o.Err != "" {
		t.Errorf("Err = %q, want empty when allow_private is true", o.Err)
	}
}
