package notify

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestDeliverWebhookClosesIdleConnections covers the transport leak: every
// attempt builds its own netguard.Transport, so nothing outside the attempt
// ever closes what it opened. Five completed 500 deliveries must leave no
// connection behind; before the fix each transport keeps its connection idle
// for the transport idle timeout (90s), so the bounded poll fails.
func TestDeliverWebhookClosesIdleConnections(t *testing.T) {
	var (
		mu     sync.Mutex
		states = map[net.Conn]http.ConnState{}
		hits   int
	)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		if s == http.StateClosed || s == http.StateHijacked {
			delete(states, c)
			return
		}
		states[c] = s
	}
	srv.Start()
	defer srv.Close()

	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL + "/hook",
		Timeout:      time.Second,
		AllowPrivate: true,
	}
	d := newWebhookDispatcher()

	const deliveries = 5
	for i := 0; i < deliveries; i++ {
		err := d.deliverWebhook(context.Background(), delivery{
			destination: dest,
			data:        testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
			payload:     `{}`,
		})
		mustErr(t, err) // the receiver always answers 500
	}

	// The server marks the connection idle only once the handler returns, so the
	// assertion is polled: it is the settled state that must hold no connection.
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		idle, open, served := 0, len(states), hits
		byState := make(map[http.ConnState]int)
		for _, s := range states {
			byState[s]++
			if s == http.StateIdle {
				idle++
			}
		}
		mu.Unlock()

		// The connection assertion is only meaningful when the receiver actually
		// saw every delivery: an empty map would otherwise pass vacuously.
		if served != deliveries {
			t.Fatalf("receiver served %d request(s), want %d", served, deliveries)
		}
		if idle == 0 && open == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %d deliveries %d connection(s) are still open (idle=%d, states=%v); "+
				"the per-attempt transport must close its idle connections",
				deliveries, open, idle, byState)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
