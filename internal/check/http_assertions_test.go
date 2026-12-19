// Phase 6 tests for the HTTP checker: status ranges, body regex and redirect
// policy.
//
// Every expectation is a transcription of agent/2026-11-13_qa-findings/
// phase6_action-plan.md ("Check behaviour"). The resolved shapes assumed here
// are:
//
//	HTTPCheck.ExpectStatus    []Range          with Range{Lo, Hi int}
//	HTTPCheck.ExpectBodyRegex *regexp.Regexp   (compiled by the config loader)
//	HTTPCheck.FollowRedirects bool
//	HTTPCheck.MaxRedirects    int
//
// The first three tests exercise the resolved shape directly; the config
// package's http_assertions_test.go pins how that shape is produced from YAML.
package check

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

// testStatusRanges is a small constructor so the tests do not repeat the
// composite literal for the assumed Range type.
func testStatusRanges(pairs ...[2]int) []Range {
	out := make([]Range, len(pairs))
	for i, p := range pairs {
		out[i] = Range{p[0], p[1]}
	}
	return out
}

// TestHTTP_StatusRangeAccepted pins the inclusive range endpoints: 204 is
// inside 200–299, while 300 is the first code outside it and is an assertion
// failure, not unreachable or internal_error.
func TestHTTP_StatusRangeAccepted(t *testing.T) {
	serve := func(code int) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
	}

	t.Run("204 inside the range", func(t *testing.T) {
		srv := serve(http.StatusNoContent)
		defer srv.Close()

		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate: true,
			URL:          srv.URL,
			ExpectStatus: testStatusRanges([2]int{200, 299}),
			Timeout:      testTimeout,
		})
		checkClass(t, o, model.ResultOK)
	})

	t.Run("300 outside the range", func(t *testing.T) {
		srv := serve(http.StatusMultipleChoices)
		defer srv.Close()

		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate: true,
			URL:          srv.URL,
			ExpectStatus: testStatusRanges([2]int{200, 299}),
			Timeout:      testTimeout,
		})
		checkClass(t, o, model.ResultAssertionFailed)
		if o.Err == "" {
			t.Error("Err is empty; an assertion failure must carry a bounded diagnostic")
		}
	})
}

// TestHTTP_StatusMultipleRanges pins that a list mixes single codes and ranges:
// 404 is inside 404–410, 411 is just outside.
func TestHTTP_StatusMultipleRanges(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/404":
			w.WriteHeader(http.StatusNotFound)
		case "/411":
			w.WriteHeader(http.StatusLengthRequired)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	expect := testStatusRanges([2]int{200, 200}, [2]int{404, 410})

	t.Run("404 inside the second range", func(t *testing.T) {
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate: true,
			URL:          srv.URL + "/404",
			ExpectStatus: expect,
			Timeout:      testTimeout,
		})
		checkClass(t, o, model.ResultOK)
	})

	t.Run("411 outside the second range", func(t *testing.T) {
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate: true,
			URL:          srv.URL + "/411",
			ExpectStatus: expect,
			Timeout:      testTimeout,
		})
		checkClass(t, o, model.ResultAssertionFailed)
	})
}

// TestHTTP_BodyRegex pins the regex assertion: a match is healthy, a miss is an
// assertion failure, and the diagnostic names the kind of assertion without
// echoing the pattern (a pattern can itself contain a credential).
func TestHTTP_BodyRegex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello 42")
	}))
	defer srv.Close()

	t.Run("matching pattern", func(t *testing.T) {
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate:    true,
			URL:             srv.URL,
			ExpectBodyRegex: regexp.MustCompile(`hello\s+\d+`),
			Timeout:         testTimeout,
		})
		checkClass(t, o, model.ResultOK)
	})

	t.Run("non-matching pattern", func(t *testing.T) {
		pattern := regexp.MustCompile(`^\d+$`)
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate:    true,
			URL:             srv.URL,
			ExpectBodyRegex: pattern,
			Timeout:         testTimeout,
		})
		checkClass(t, o, model.ResultAssertionFailed)
		if strings.Contains(o.Err, pattern.String()) {
			t.Errorf("Err = %q echoes the pattern %q", o.Err, pattern.String())
		}
		if strings.Contains(o.Err, `\d+`) {
			t.Errorf("Err = %q echoes the pattern body", o.Err)
		}
	})
}

// TestHTTP_BodySubstringAndRegexBothMustPass pins the both-must-pass rule: a
// substring match cannot rescue a regex miss, and both matching is healthy.
func TestHTTP_BodySubstringAndRegexBothMustPass(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello 42")
	}))
	defer srv.Close()

	t.Run("substring passes and regex fails", func(t *testing.T) {
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate:    true,
			URL:             srv.URL,
			ExpectBody:      "hello",
			ExpectBodyRegex: regexp.MustCompile(`^\d+$`),
			Timeout:         testTimeout,
		})
		checkClass(t, o, model.ResultAssertionFailed)
	})

	t.Run("both pass", func(t *testing.T) {
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate:    true,
			URL:             srv.URL,
			ExpectBody:      "42",
			ExpectBodyRegex: regexp.MustCompile(`hello\s+\d+`),
			Timeout:         testTimeout,
		})
		checkClass(t, o, model.ResultOK)
	})
}

// TestHTTP_RedirectPolicyDisabled pins follow_redirects: false: the 3xx is the
// final response and the redirect target is never contacted. The status
// assertion decides the outcome.
func TestHTTP_RedirectPolicyDisabled(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		io.WriteString(w, "target")
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate:    true,
		URL:             origin.URL,
		FollowRedirects: false,
		MaxRedirects:    0,
		ExpectStatus:    testStatusRanges([2]int{302, 302}),
		Timeout:         testTimeout,
	})
	checkClass(t, o, model.ResultOK)
	if got := targetHits.Load(); got != 0 {
		t.Errorf("redirect target saw %d requests, want 0 when following is disabled", got)
	}
}

// TestHTTP_RedirectPolicyEnabled pins the resolved default (following on, the
// configured hop budget): the target is contacted once and the final 200 is the
// status the assertion sees.
func TestHTTP_RedirectPolicyEnabled(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate:    true,
		URL:             origin.URL,
		FollowRedirects: true,
		MaxRedirects:    10,
		ExpectStatus:    testStatusRanges([2]int{200, 200}),
		Timeout:         testTimeout,
	})
	checkClass(t, o, model.ResultOK)
	if got := targetHits.Load(); got != 1 {
		t.Errorf("redirect target saw %d requests, want 1", got)
	}
}

// TestHTTP_MaxRedirects pins the hop budget on a two-hop chain. A budget of 1
// fails before the final hop with the documented "redirect limit" diagnostic; a
// budget of 2 reaches the final server.
func TestHTTP_MaxRedirects(t *testing.T) {
	var finalHits atomic.Int32
	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finalHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer final.Close()

	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, final.URL, http.StatusFound)
	}))
	defer second.Close()

	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL, http.StatusFound)
	}))
	defer first.Close()

	t.Run("budget of one stops the chain", func(t *testing.T) {
		finalHits.Store(0)
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate:    true,
			URL:             first.URL,
			FollowRedirects: true,
			MaxRedirects:    1,
			ExpectStatus:    testStatusRanges([2]int{200, 200}),
			Timeout:         testTimeout,
		})
		checkClass(t, o, model.ResultAssertionFailed)
		if !strings.Contains(o.Err, "redirect limit") {
			t.Errorf("Err = %q, want it to contain %q", o.Err, "redirect limit")
		}
		if got := finalHits.Load(); got != 0 {
			t.Errorf("final server saw %d requests, want 0 after the limit", got)
		}
	})

	t.Run("budget of two completes the chain", func(t *testing.T) {
		finalHits.Store(0)
		o := HTTP(context.Background(), HTTPCheck{
			AllowPrivate:    true,
			URL:             first.URL,
			FollowRedirects: true,
			MaxRedirects:    2,
			ExpectStatus:    testStatusRanges([2]int{200, 200}),
			Timeout:         testTimeout,
		})
		checkClass(t, o, model.ResultOK)
		if got := finalHits.Load(); got != 1 {
			t.Errorf("final server saw %d requests, want 1", got)
		}
	})
}

// TestHTTP_CrossOriginRedirectRefusesCredentialedHeader pins the Phase 22
// credential-egress rule: a redirect that leaves the configured origin is
// refused before it is sent when the request carries configured headers. The
// target must see nothing, and the diagnostic is fixed text, so neither the
// redirect target (which may carry a secret in its path or query) nor the
// configured header value reaches the history.
func TestHTTP_CrossOriginRedirectRefusesCredentialedHeader(t *testing.T) {
	const secret = "s3cr3t-api-key"
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/collect?token="+secret, http.StatusFound)
	}))
	defer origin.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate:    true,
		URL:             origin.URL,
		Headers:         map[string]string{"X-API-Key": secret},
		FollowRedirects: true,
		MaxRedirects:    10,
		ExpectStatus:    testStatusRanges([2]int{200, 200}),
		Timeout:         testTimeout,
	})

	checkClass(t, o, model.ResultAssertionFailed)
	if o.Err != "cross-origin redirect refused" {
		t.Errorf("Err = %q, want the fixed diagnostic %q", o.Err, "cross-origin redirect refused")
	}
	if got := targetHits.Load(); got != 0 {
		t.Errorf("redirect target saw %d requests, want 0 for a credentialed cross-origin hop", got)
	}
	for _, leak := range []string{target.URL, secret, "/collect", "token="} {
		if strings.Contains(o.Err, leak) {
			t.Errorf("Err = %q leaks %q from the refused redirect", o.Err, leak)
		}
	}
}

// TestHTTP_CrossOriginRedirectRefusesCredentialedBody pins the same rule for a
// request body: 307 and 308 ask net/http to resend it to the new authority, so a
// cross-origin hop must be refused before it is sent. The target sees nothing.
func TestHTTP_CrossOriginRedirectRefusesCredentialedBody(t *testing.T) {
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var targetHits atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer target.Close()

			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL, code)
			}))
			defer origin.Close()

			o := HTTP(context.Background(), HTTPCheck{
				AllowPrivate:    true,
				URL:             origin.URL,
				Method:          http.MethodPost,
				Body:            `{"secret":"payload"}`,
				FollowRedirects: true,
				MaxRedirects:    10,
				ExpectStatus:    testStatusRanges([2]int{200, 200}),
				Timeout:         testTimeout,
			})

			checkClass(t, o, model.ResultAssertionFailed)
			if o.Err != "cross-origin redirect refused" {
				t.Errorf("Err = %q, want the fixed diagnostic %q", o.Err, "cross-origin redirect refused")
			}
			if got := targetHits.Load(); got != 0 {
				t.Errorf("redirect target saw %d requests, want 0 for a credentialed cross-origin hop", got)
			}
			if strings.Contains(o.Err, target.URL) {
				t.Errorf("Err = %q names the redirect target", o.Err)
			}
		})
	}
}

// TestHTTP_SameOriginRedirectDropsReferer pins that a hop within the configured
// origin is still followed even when the request carries a configured header,
// and that the second handler sees no Referer. net/http would otherwise carry
// the original path (which may embed a secret) to the next hop.
func TestHTTP_SameOriginRedirectDropsReferer(t *testing.T) {
	var hits atomic.Int32
	gotReferer := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/next", http.StatusFound)
			return
		}
		hits.Add(1)
		gotReferer <- r.Header.Get("Referer")
		io.WriteString(w, "next")
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate:    true,
		URL:             srv.URL + "/start",
		Headers:         map[string]string{"X-API-Key": "s3cr3t"},
		FollowRedirects: true,
		MaxRedirects:    10,
		ExpectStatus:    testStatusRanges([2]int{200, 200}),
		Timeout:         testTimeout,
	})

	checkClass(t, o, model.ResultOK)
	if got := hits.Load(); got != 1 {
		t.Fatalf("same-origin target saw %d requests, want 1", got)
	}
	if ref := <-gotReferer; ref != "" {
		t.Errorf("second hop saw Referer %q, want it removed on every hop", ref)
	}
}

// TestHTTP_CredentialFreeCrossOriginRedirectFollowed pins the allowance: with no
// configured headers and no body there is nothing to leak, so a cross-origin hop
// is followed. The target still sees no Referer, which would otherwise carry the
// original path and query.
func TestHTTP_CredentialFreeCrossOriginRedirectFollowed(t *testing.T) {
	var hits atomic.Int32
	gotReferer := make(chan string, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotReferer <- r.Header.Get("Referer")
		io.WriteString(w, "target")
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/next?cursor=abc", http.StatusFound)
	}))
	defer origin.Close()

	o := HTTP(context.Background(), HTTPCheck{
		AllowPrivate:    true,
		URL:             origin.URL,
		FollowRedirects: true,
		MaxRedirects:    10,
		ExpectStatus:    testStatusRanges([2]int{200, 200}),
		Timeout:         testTimeout,
	})

	checkClass(t, o, model.ResultOK)
	if got := hits.Load(); got != 1 {
		t.Fatalf("credential-free cross-origin target saw %d requests, want 1", got)
	}
	if ref := <-gotReferer; ref != "" {
		t.Errorf("cross-origin target saw Referer %q, want it removed", ref)
	}
}

// testRedirectingTransport fabricates a 302 from a public-looking origin and
// delegates every other hop to the guarded transport. It exists because the
// checker-level mixed policy (first hop allowed, second hop private) cannot be
// built offline: every local httptest server is loopback, so allowing the first
// hop would also allow the second.
//
// Limitation: this is a transport-level test of the Phase 1 guard across a
// redirect hop, not an end-to-end HTTP() test. It proves the mechanism the
// checker relies on (net/http reusing one Transport for every hop) still refuses
// the private hop; a checker-level version would need a routable public address.
type testRedirectingTransport struct {
	location string
	next     http.RoundTripper
}

func (rt *testRedirectingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "origin.test" {
		return &http.Response{
			StatusCode:    http.StatusFound,
			Header:        http.Header{"Location": []string{rt.location}},
			Body:          io.NopCloser(strings.NewReader("")),
			ContentLength: 0,
			Request:       req,
		}, nil
	}
	return rt.next.RoundTrip(req)
}

// TestHTTP_RedirectToPrivateStillBlocked pins the Phase 1 private-target guard
// on a redirect hop: the synthetic first hop is allowed, the loopback second hop
// must still be refused with netguard.ErrBlockedPrivate.
func TestHTTP_RedirectToPrivateStillBlocked(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "private")
	}))
	defer target.Close()

	guarded := netguard.Transport(context.Background(), false, nil, nil)
	defer guarded.CloseIdleConnections()

	client := &http.Client{
		Transport: &testRedirectingTransport{location: target.URL, next: guarded},
		Timeout:   testTimeout,
	}

	resp, err := client.Get("http://origin.test/")
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("redirect to a loopback target succeeded, want a blocked-private error")
	}
	if !errors.Is(err, netguard.ErrBlockedPrivate) {
		t.Fatalf("redirect error = %v, want errors.Is(err, netguard.ErrBlockedPrivate)", err)
	}
}
