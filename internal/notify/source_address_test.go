package notify

// Webhook delivery inherits the global outbound source address (Phase 19).
// There is no per-destination key: the Dispatcher resolves the global value once
// at construction and hands it to the guarded transport and dialer.

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

func sourceAddressDispatcher(t *testing.T, global string) *Dispatcher {
	t.Helper()
	cfg := &config.Config{
		Risu: config.Risu{Networking: config.Networking{
			OutboundSourceAddress: global,
		}},
		Notifications: &config.Notifications{
			Destinations: []*config.Destination{},
		},
	}
	return NewDispatcher(cfg, nil, clock.Real(), discardLogger())
}

func TestWebhookBindsGlobalSourceAddress(t *testing.T) {
	seen := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		seen <- host
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := sourceAddressDispatcher(t, "127.0.0.2")
	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL,
		Timeout:      time.Second,
		AllowPrivate: true,
	}
	data := testData(model.KindMonitor, "web", model.StateUp, model.StateDown)

	if err := d.deliverWebhook(context.Background(), delivery{destination: dest, data: data, payload: `{}`}); err != nil {
		t.Fatalf("deliverWebhook: %v", err)
	}
	if got := <-seen; got != "127.0.0.2" {
		t.Errorf("webhook server saw source %q, want the global 127.0.0.2", got)
	}
}

// TestWebhookInvalidGlobalSourceFailsClosed: an unparsable global source is not
// a reason to use the route default. Every attempt fails with fixed text that
// names the destination and never echoes the configured value.
func TestWebhookInvalidGlobalSourceFailsClosed(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	const bad = "vpn.example.com"
	d := sourceAddressDispatcher(t, bad)
	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL,
		Timeout:      time.Second,
		AllowPrivate: true,
	}
	data := testData(model.KindMonitor, "web", model.StateUp, model.StateDown)

	err := d.deliverWebhook(context.Background(), delivery{destination: dest, data: data, payload: `{}`})
	if err == nil {
		t.Fatal("deliverWebhook succeeded with an invalid global source, want a failed attempt")
	}
	const want = "notify: webhook hook: invalid outbound source address"
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
	if strings.Contains(err.Error(), bad) {
		t.Errorf("error %q echoes the configured source address", err.Error())
	}
	if hits != 0 {
		t.Errorf("server saw %d request(s), want 0: an invalid source must not fall back to the route default", hits)
	}
}

// TestWebhookUnsetSourceAddressUsesRouteDefault: with no global source the
// delivery keeps the previous behaviour.
func TestWebhookUnsetSourceAddressUsesRouteDefault(t *testing.T) {
	seen := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		seen <- host
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := sourceAddressDispatcher(t, "")
	if d.source != nil {
		t.Fatalf("Dispatcher source = %+v, want nil for an unset global", d.source)
	}
	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL,
		Timeout:      time.Second,
		AllowPrivate: true,
	}
	data := testData(model.KindMonitor, "web", model.StateUp, model.StateDown)

	if err := d.deliverWebhook(context.Background(), delivery{destination: dest, data: data, payload: `{}`}); err != nil {
		t.Fatalf("deliverWebhook: %v", err)
	}
	if got := <-seen; got != "127.0.0.1" {
		t.Errorf("webhook server saw source %q, want the route default 127.0.0.1", got)
	}
}
