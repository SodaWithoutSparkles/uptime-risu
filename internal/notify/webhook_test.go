package notify

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

func newWebhookDispatcher() *Dispatcher {
	return &Dispatcher{httpClient: &http.Client{}, log: discardLogger()}
}

func TestDeliverWebhookPassesSendDeadlineToDNSFailover(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	deadline := time.Now().Add(2 * time.Second)
	prev := netguard.LookupIPAddr
	netguard.LookupIPAddr = func(ctx context.Context, _ string, _ *netguard.Source) ([]net.IPAddr, error) {
		if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
			t.Errorf("lookup deadline = %v, want %v", got, deadline)
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.2")}, {IP: addr.IP}}, nil
	}
	t.Cleanup(func() { netguard.LookupIPAddr = prev })

	d := newWebhookDispatcher()
	err := d.deliverWebhook(context.Background(), delivery{
		destination: &config.Destination{
			ID:           "hook",
			Type:         config.DestinationTypeWebhook,
			URL:          "http://multi.test:" + strconv.Itoa(addr.Port),
			AllowPrivate: true,
		},
		payload:      `{}`,
		sendDeadline: deadline,
	})
	if err != nil {
		t.Fatalf("deliverWebhook: %v", err)
	}
}

// TestDeliverWebhookRendersBodyHeaderAndToken covers §9.2: URL, header and body
// templates render with the documented variables, and the token becomes the
// bearer credential.
func TestDeliverWebhookRendersBodyHeaderAndToken(t *testing.T) {
	type captured struct {
		path, body, eventHeader, auth, contentType string
	}
	got := make(chan captured, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- captured{
			path:        r.URL.Path,
			body:        string(body),
			eventHeader: r.Header.Get("X-Event"),
			auth:        r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL + "/incidents/{{.ResourceID}}",
		Token:        "secret-token",
		Headers:      map[string]string{"X-Event": "{{.Event}}"},
		Body:         `{"event":"{{.Event}}","class":"{{.Class}}","diag":"{{.Diagnostic}}"}`,
		Timeout:      time.Second,
		AllowPrivate: true,
	}
	data := testData(model.KindMonitor, "web", model.StateUp, model.StateDown)
	data.Event = "opened"
	data.Class = classOf(model.ResultConfigError)
	data.Diagnostic = "no such file"

	d := newWebhookDispatcher()
	if err := d.deliverWebhook(context.Background(), delivery{destination: dest, data: data, payload: `{"canonical":true}`}); err != nil {
		t.Fatalf("deliverWebhook: %v", err)
	}

	c := <-got
	if c.path != "/incidents/web" {
		t.Errorf("path = %q, want /incidents/web", c.path)
	}
	if c.eventHeader != "opened" {
		t.Errorf("X-Event = %q, want opened", c.eventHeader)
	}
	if c.auth != "Bearer secret-token" {
		t.Errorf("Authorization = %q", c.auth)
	}
	if c.contentType != "application/json" {
		t.Errorf("Content-Type = %q", c.contentType)
	}
	want := `{"event":"opened","class":"config_error","diag":"no such file"}`
	if c.body != want {
		t.Errorf("body = %q, want %q", c.body, want)
	}
}

// TestDeliverWebhookDefaultBodyIsCanonicalJSON covers "empty body means the
// canonical payload".
func TestDeliverWebhookDefaultBodyIsCanonicalJSON(t *testing.T) {
	body := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body <- string(b)
	}))
	defer srv.Close()

	dest := &config.Destination{ID: "hook", Type: config.DestinationTypeWebhook, URL: srv.URL, Timeout: time.Second, AllowPrivate: true}
	d := newWebhookDispatcher()
	if err := d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{"event":"opened"}`,
	}); err != nil {
		t.Fatalf("deliverWebhook: %v", err)
	}
	if got := <-body; got != `{"event":"opened"}` {
		t.Errorf("body = %q, want the canonical payload", got)
	}
}

// TestDeliverWebhookNon2xxFails covers the status-only error.
func TestDeliverWebhookNon2xxFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("huge and sensitive body"))
	}))
	defer srv.Close()

	dest := &config.Destination{ID: "hook", Type: config.DestinationTypeWebhook, URL: srv.URL, Timeout: time.Second, AllowPrivate: true}
	d := newWebhookDispatcher()
	err := d.deliverWebhook(context.Background(), delivery{destination: dest, data: testData(model.KindMonitor, "web", model.StateUp, model.StateDown), payload: `{}`})
	mustErr(t, err)
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("error = %v, want it to name the status", err)
	}
	if strings.Contains(err.Error(), "sensitive") {
		t.Errorf("error leaked the response body: %v", err)
	}
}

// TestDeliverWebhookRenderingErrorIsFailure covers "rendering errors are
// delivery failures".
func TestDeliverWebhookRenderingErrorIsFailure(t *testing.T) {
	dest := &config.Destination{ID: "hook", Type: config.DestinationTypeWebhook, URL: "http://example.invalid/{{.NotAVariable}}", Timeout: time.Second}
	d := newWebhookDispatcher()
	err := d.deliverWebhook(context.Background(), delivery{destination: dest, data: testData(model.KindMonitor, "web", model.StateUp, model.StateDown), payload: `{}`})
	mustErr(t, err)
	if !strings.Contains(err.Error(), "render") {
		t.Errorf("error = %v, want a rendering error", err)
	}
}

// TestDeliverWebhookTemplateCannotReachOtherState asserts an undocumented field
// is an execution error rather than an empty string.
func TestDeliverWebhookTemplateCannotReachOtherState(t *testing.T) {
	dest := &config.Destination{
		ID: "hook", Type: config.DestinationTypeWebhook,
		URL:     "http://example.invalid/",
		Headers: map[string]string{"X-Leak": "{{.Token}}"},
		Timeout: time.Second,
	}
	d := newWebhookDispatcher()
	err := d.deliverWebhook(context.Background(), delivery{destination: dest, data: testData(model.KindMonitor, "web", model.StateUp, model.StateDown), payload: `{}`})
	mustErr(t, err)
}

// TestDeliverWebhookInjectedTransportKeepsGuard is the regression for the test
// seam: an injected *http.Transport must keep the private-address guard, not
// replace it. The same injected transport then delivers once the destination
// opts in.
func TestDeliverWebhookInjectedTransportKeepsGuard(t *testing.T) {
	got := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := &Dispatcher{httpClient: &http.Client{Transport: &http.Transport{}}, log: discardLogger()}

	blocked := &config.Destination{
		ID: "hook", Type: config.DestinationTypeWebhook, URL: srv.URL + "/hook",
		Timeout: time.Second, AllowPrivate: false,
	}
	err := d.deliverWebhook(context.Background(), delivery{
		destination: blocked,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{}`,
	})
	mustErr(t, err)
	if !strings.Contains(err.Error(), "blocked private address") {
		t.Errorf("error = %v, want the injected transport to keep the guard", err)
	}

	allowed := &config.Destination{
		ID: "hook", Type: config.DestinationTypeWebhook, URL: srv.URL + "/hook",
		Timeout: time.Second, AllowPrivate: true,
	}
	if err := d.deliverWebhook(context.Background(), delivery{
		destination: allowed,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{}`,
	}); err != nil {
		t.Fatalf("deliverWebhook with allow_private true: %v", err)
	}

	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("the receiver never saw the delivery")
	}
}

// TestDeliverWebhookInjectedTransportCannotBypassGuard is the regression for the
// HTTPS hole in the test seam: a transport that injects DialTLSContext would
// make its own TCP connection on every TLS hop, so the guarded DialContext never
// runs. The hook is deliberately cleared, so the HTTPS destination is refused by
// the guard before any request reaches the receiver.
func TestDeliverWebhookInjectedTransportCannotBypassGuard(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tlsConfig := srv.Client().Transport.(*http.Transport).TLSClientConfig
	d := &Dispatcher{httpClient: &http.Client{Transport: &http.Transport{
		// Without the clearing, this hook dials the loopback TLS listener
		// directly and delivers the request, bypassing allow_private: false.
		DialTLSContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialer := &tls.Dialer{NetDialer: &net.Dialer{}, Config: tlsConfig}
			return dialer.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}}, log: discardLogger()}

	dest := &config.Destination{
		ID: "hook", Type: config.DestinationTypeWebhook,
		URL:     "https://" + srv.Listener.Addr().String() + "/hook",
		Timeout: time.Second, AllowPrivate: false,
	}
	err := d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{}`,
	})
	mustErr(t, err)
	if !strings.Contains(err.Error(), "blocked private address") {
		t.Errorf("error = %v, want the injected TLS hook to be subject to the guard", err)
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("receiver saw %d request(s), want 0", got)
	}
}

// mapTimeoutError is a net.Error timeout without a context cause, like the one
// http.Client produces when its own Timeout fires.
type mapTimeoutError struct{}

func (mapTimeoutError) Error() string   { return "i/o timeout" }
func (mapTimeoutError) Timeout() bool   { return true }
func (mapTimeoutError) Temporary() bool { return true }

// TestWebhookFailureMapping pins the classification to fixed categories: no
// branch may return any part of err.Error(), because a *url.Error names the
// request URL and dial address (which may carry a credential), a *net.DNSError
// names the host, and a redirect parse error quotes the Location header.
func TestWebhookFailureMapping(t *testing.T) {
	urlErr := func(cause error) error {
		return &url.Error{Op: "Post", URL: "https://user:sekrit@example.com/hook?token=sekrit", Err: cause}
	}
	syscallErr := func(errno syscall.Errno, op string) error {
		return urlErr(&net.OpError{Op: op, Net: "tcp", Err: os.NewSyscallError(op, errno)})
	}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"deadline", fmt.Errorf("post: %w", context.DeadlineExceeded), "request timed out"},
		{"client timeout", urlErr(mapTimeoutError{}), "request timed out"},
		{"cancel", urlErr(context.Canceled), "request canceled"},
		{"dns failure", urlErr(&net.DNSError{Err: "server misbehaving", Name: "example.com"}), "name resolution failed"},
		{"connection refused", syscallErr(syscall.ECONNREFUSED, "dial"), "connection refused"},
		{"connection reset", syscallErr(syscall.ECONNRESET, "read"), "connection reset"},
		{"network unreachable", syscallErr(syscall.ENETUNREACH, "dial"), "network unreachable"},
		{"host unreachable", syscallErr(syscall.EHOSTUNREACH, "dial"), "network unreachable"},
		{"tls verification", urlErr(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}), "TLS failure"},
		{"blocked private address", urlErr(netguard.CheckIP(net.ParseIP("127.0.0.1"), false)), "blocked private address"},
		{"location parse", urlErr(fmt.Errorf("failed to parse Location header %q", "https://exa mple.com/%zz?token=sekrit")), "request failed"},
		{"plain error", urlErr(fmt.Errorf("invalid character %q in host name", " ")), "request failed"},
		{"bare url error", urlErr(nil), "request failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := webhookFailure(tt.err)
			if got != tt.want {
				t.Errorf("webhookFailure() = %q, want %q", got, tt.want)
			}
			for _, frag := range []string{"sekrit", "%zz", "example.com", "user", "127.0.0.1"} {
				if strings.Contains(got, frag) {
					t.Errorf("webhookFailure() = %q contains %q", got, frag)
				}
			}
		})
	}
}

// TestWebhook_PrivateTargetBlocked pins the webhook side of the private-address
// policy: a loopback destination with allow_private false fails delivery with
// the netguard diagnostic, which is what reaches the job's last_error.
func TestWebhook_PrivateTargetBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL + "/hook",
		Timeout:      time.Second,
		AllowPrivate: false,
	}
	d := newWebhookDispatcher()
	err := d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{}`,
	})
	mustErr(t, err)
	if !strings.Contains(err.Error(), "blocked private address") {
		t.Errorf("error = %v, want it to contain %q", err, "blocked private address")
	}
}

// TestWebhook_PrivateTargetAllowed proves the per-destination opt-in delivers.
func TestWebhook_PrivateTargetAllowed(t *testing.T) {
	got := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- struct{}{}
		w.WriteHeader(http.StatusOK)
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
	if err := d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{}`,
	}); err != nil {
		t.Fatalf("deliverWebhook with allow_private true: %v", err)
	}

	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("the receiver never saw the delivery")
	}
}

// TestWebhook_DestinationAllowPrivateFromConfig proves the YAML key reaches
// delivery end to end: the resolved destination carries allow_private and the
// delivery to a loopback receiver succeeds.
func TestWebhook_DestinationAllowPrivateFromConfig(t *testing.T) {
	got := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	src := fmt.Sprintf(`
notifications:
  destinations:
    - id: hook
      type: webhook
      url: %s/hook
      allow_private: true
`, srv.URL)
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write temporary configuration: %v", err)
	}
	cfg, diags := config.Load(path, config.Options{})
	if diags.HasErrors() {
		t.Fatalf("Load reported errors: %v", diags.Errors)
	}
	if cfg == nil || cfg.Notifications == nil || len(cfg.Notifications.Destinations) != 1 {
		t.Fatalf("config did not resolve the webhook destination: %+v", cfg)
	}
	dest := cfg.Notifications.Destinations[0]
	if !dest.AllowPrivate {
		t.Fatal("Destination.AllowPrivate = false, want the YAML key resolved to true")
	}

	d := newWebhookDispatcher()
	if err := d.deliverWebhook(context.Background(), delivery{
		destination: dest,
		data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:     `{}`,
	}); err != nil {
		t.Fatalf("deliverWebhook from resolved config: %v", err)
	}

	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("the receiver never saw the delivery")
	}
}
