package notify

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestDeliverWebhookRefusesCrossOriginRedirect is the §1 regression: Go copies
// non-sensitive custom headers to a redirected host, sets Referer across
// HTTPS→HTTPS (leaking a secret path or query) and resends the body on 307/308.
// A hop to another origin must therefore be refused before it is sent, with the
// fixed diagnostic and without echoing either URL.
func TestDeliverWebhookRefusesCrossOriginRedirect(t *testing.T) {
	const (
		wantErr     = "notify: webhook hook: cross-origin redirect refused"
		headerValue = "sekrit-header-value"
	)
	for _, code := range []int{
		http.StatusFound,             // 302: method rewritten, headers still copied
		http.StatusTemporaryRedirect, // 307: body and headers resent
		http.StatusPermanentRedirect, // 308: body and headers resent
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var (
				secondHits   atomic.Int32
				headerLeaked atomic.Bool
			)
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				secondHits.Add(1)
				if r.Header.Get("X-Api-Key") != "" {
					headerLeaked.Store(true)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer second.Close()

			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, second.URL+"/stolen", code)
			}))
			defer first.Close()

			dest := &config.Destination{
				ID:           "hook",
				Type:         config.DestinationTypeWebhook,
				URL:          first.URL + "/hook",
				Headers:      map[string]string{"X-Api-Key": headerValue},
				Timeout:      time.Second,
				AllowPrivate: true,
			}
			d := newWebhookDispatcher()
			err := d.deliverWebhook(context.Background(), delivery{
				destination: dest,
				data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
				payload:     `{"canonical":true}`,
			})
			mustErr(t, err)

			// The whole message is fixed: it names the destination, never a URL,
			// a Location or the other origin.
			if got := err.Error(); got != wantErr {
				t.Errorf("error = %q, want %q", got, wantErr)
			}
			for _, frag := range []string{first.URL, second.URL, "127.0.0.1", "stolen", headerValue} {
				if strings.Contains(err.Error(), frag) {
					t.Errorf("error %q contains %q", err.Error(), frag)
				}
			}

			if got := secondHits.Load(); got != 0 {
				t.Errorf("cross-origin destination received %d request(s), want 0", got)
			}
			if headerLeaked.Load() {
				t.Error("the X-Api-Key header reached the cross-origin destination")
			}
		})
	}
}

// TestDeliverWebhookFollowsSameOriginRedirect pins the allowed half of the rule:
// a same-origin hop is followed, and the documented custom header and body still
// arrive.
func TestDeliverWebhookFollowsSameOriginRedirect(t *testing.T) {
	var (
		one, two atomic.Int32
		headers  = make(chan string, 2)
		bodies   = make(chan string, 2)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/one":
			one.Add(1)
			http.Redirect(w, r, "/two", http.StatusTemporaryRedirect)
		case "/two":
			two.Add(1)
			headers <- r.Header.Get("X-Api-Key")
			b, _ := io.ReadAll(r.Body)
			bodies <- string(b)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL + "/one",
		Headers:      map[string]string{"X-Api-Key": "sekrit-header-value"},
		Timeout:      time.Second,
		AllowPrivate: true,
	}
	d := newWebhookDispatcher()
	if err := d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{"canonical":true}`,
	}); err != nil {
		t.Fatalf("deliverWebhook: %v", err)
	}

	if got := one.Load(); got != 1 {
		t.Errorf("the first hop saw %d request(s), want 1", got)
	}
	if got := two.Load(); got != 1 {
		t.Errorf("the same-origin target saw %d request(s), want 1", got)
	}
	if got := <-headers; got != "sekrit-header-value" {
		t.Errorf("X-Api-Key at the same-origin target = %q", got)
	}
	if got := <-bodies; got != `{"canonical":true}` {
		t.Errorf("body at the same-origin target = %q", got)
	}
}

// TestDeliverWebhookSameOriginRedirectDropsReferer is the phase 22 §10
// regression: net/http sets Referer on a redirect, so a permitted same-origin hop
// still carries the original webhook path and query to another handler or tenant
// on the same origin. Every hop must clear it, same-origin included, and the
// delivery must still succeed.
func TestDeliverWebhookSameOriginRedirectDropsReferer(t *testing.T) {
	var (
		hits     atomic.Int32
		referers = make(chan string, 1)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hook":
			http.Redirect(w, r, "/next", http.StatusTemporaryRedirect)
		case "/next":
			hits.Add(1)
			referers <- r.Header.Get("Referer")
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL + "/hook?token=sekrit",
		Timeout:      time.Second,
		AllowPrivate: true,
	}
	d := newWebhookDispatcher()
	if err := d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{"canonical":true}`,
	}); err != nil {
		t.Fatalf("deliverWebhook: %v", err)
	}

	if got := hits.Load(); got != 1 {
		t.Errorf("the same-origin target saw %d request(s), want 1", got)
	}
	if got := <-referers; got != "" {
		t.Errorf("Referer at the same-origin target = %q, want empty", got)
	}
}

// TestDeliverWebhookMalformedLocationDoesNotLeak is the §7 regression: Go parses
// the Location header before CheckRedirect runs, and the parse error quotes the
// header text. A malformed Location can therefore carry a secret into the
// delivery error, which is stored as the job's last_error, so the failure must be
// fixed text. The delivery still fails: the redirect cannot be followed.
func TestDeliverWebhookMalformedLocationDoesNotLeak(t *testing.T) {
	const malformed = "https://exa mple.com/%zz?token=sekrit"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Location", malformed)
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL + "/hook",
		Timeout:      time.Second,
		AllowPrivate: true,
	}
	d := newWebhookDispatcher()
	err := d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{}`,
	})
	mustErr(t, err)

	// Fixed text: the malformed redirect is named by the destination only.
	const wantErr = "notify: webhook hook: request failed"
	if got := err.Error(); got != wantErr {
		t.Errorf("error = %q, want %q", got, wantErr)
	}
	for _, frag := range []string{"sekrit", "%zz", "token=", "exa mple", "Location"} {
		if strings.Contains(err.Error(), frag) {
			t.Errorf("error %q contains %q", err.Error(), frag)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("provider saw %d request(s), want 1 (the malformed hop must not be sent)", got)
	}
}

// TestDeliverWebhookRefusesScopedIPv6Redirect is the phase 16 §2 regression: a
// zone is an interface name resolved case-sensitively by the OS, so a redirect
// from [::1%lo] to [::1%LO] can reach a different host at the same address. A
// 307/308 would resend the body and copy custom headers there, so any scoped
// authority on either side refuses the hop. The scoped spelling is conservative:
// even a byte-identical zone is refused.
func TestDeliverWebhookRefusesScopedIPv6Redirect(t *testing.T) {
	zone := loopbackInterfaceName(t)

	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback listener: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port

	var (
		nextHits   atomic.Int32
		headerLeak atomic.Bool
		bodyLeaked atomic.Bool
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hook":
			w.Header().Set("Location", fmt.Sprintf("http://[::1%%25%s]:%d/next", strings.ToUpper(zone), port))
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/next":
			nextHits.Add(1)
			if r.Header.Get("X-Api-Key") != "" {
				headerLeak.Store(true)
			}
			if b, _ := io.ReadAll(r.Body); len(b) > 0 {
				bodyLeaked.Store(true)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          fmt.Sprintf("http://[::1%%25%s]:%d/hook", zone, port),
		Headers:      map[string]string{"X-Api-Key": "sekrit-header-value"},
		Timeout:      2 * time.Second,
		AllowPrivate: true,
	}
	d := newWebhookDispatcher()
	err = d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{"canonical":true}`,
	})
	mustErr(t, err)
	if got, want := err.Error(), "notify: webhook hook: cross-origin redirect refused"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	if got := nextHits.Load(); got != 0 {
		t.Errorf("the zoned hop received %d request(s), want 0", got)
	}
	if headerLeak.Load() {
		t.Error("the X-Api-Key header reached the zoned hop")
	}
	if bodyLeaked.Load() {
		t.Error("the body reached the zoned hop")
	}
}

// loopbackInterfaceName returns the name of a loopback interface, used as an
// IPv6 zone the test can spell in two cases.
func loopbackInterfaceName(t *testing.T) string {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("list interfaces: %v", err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			return iface.Name
		}
	}
	t.Skip("no loopback interface")
	return ""
}

// TestDeliverWebhookRedirectLimit: same-origin redirects stay bounded, and the
// limit failure is fixed text that echoes no URL either.
func TestDeliverWebhookRedirectLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer srv.Close()

	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL + "/loop",
		Timeout:      5 * time.Second,
		AllowPrivate: true,
	}
	d := newWebhookDispatcher()
	err := d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{}`,
	})
	mustErr(t, err)
	if got, want := err.Error(), "notify: webhook hook: redirect limit exceeded"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	if strings.Contains(err.Error(), srv.URL) {
		t.Errorf("error %q echoes the URL", err.Error())
	}
}
