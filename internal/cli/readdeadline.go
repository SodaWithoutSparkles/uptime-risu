package cli

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// readDeadlineTracker reports the last read deadline the HTTP server set on one
// connection. The anonymous history route's body bound needs it: net/http starts
// the global read deadline when the connection is accepted, so by the time a
// request reaches a handler only part of risu.networking.read_timeout remains,
// and a fresh 5 s budget must not extend that.
type readDeadlineTracker interface {
	ReadDeadline() time.Time
}

// readDeadlineKey carries a connection's tracker into every request served on
// it.
type readDeadlineKey struct{}

// trackingConn records the read deadlines net/http arms on the connection and
// delegates them to it. The server sets the header deadline and then the whole
// request deadline through SetReadDeadline, so the recorded value is the
// connection's actual remaining budget when the handler runs.
type trackingConn struct {
	net.Conn

	mu       sync.Mutex
	deadline time.Time
}

// SetReadDeadline records t and arms it on the connection.
func (c *trackingConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetReadDeadline(t)
}

// ReadDeadline returns the last deadline set on the connection, or the zero time
// when none was recorded.
func (c *trackingConn) ReadDeadline() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deadline
}

// CloseWrite forwards the half-close of the write side to the underlying
// connection when it has one. net/http type-asserts the accepted connection for
// CloseWrite when it answers a request whose body it did not consume: it flushes
// the response and sends FIN, then waits briefly before the full close, so a
// client still uploading sees the final error instead of an RST that may discard
// it. The embedded net.Conn interface does not promote that method, so without
// this wrapper the assertion fails and the server cannot half-close at all.
//
// A connection that has no CloseWrite (an in-memory pipe, a test fake) gets a
// no-op: the server then closes the whole connection, the best it can do.
func (c *trackingConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// CloseRead is CloseWrite's read-side counterpart, forwarded the same way. The
// server does not use it, but a wrapper that hides an optional interface is a
// trap for the next caller that looks for one.
func (c *trackingConn) CloseRead() error {
	if cr, ok := c.Conn.(interface{ CloseRead() error }); ok {
		return cr.CloseRead()
	}
	return nil
}

// trackingListener wraps every accepted connection so the server's read deadline
// is observable from a handler. Accept errors are returned unchanged, and Close
// is the embedded listener's: http.Server.Shutdown closes the listener it was
// given, which closes the underlying socket.
type trackingListener struct {
	net.Listener
}

func (l trackingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &trackingConn{Conn: conn}, nil
}

// withReadDeadlineTracker is http.Server.ConnContext: it puts the connection's
// tracker (when the accepted conn has one) into the base context of every
// request on it, so a handler can read the deadline without seeing the socket.
func withReadDeadlineTracker(ctx context.Context, conn net.Conn) context.Context {
	if tracker, ok := conn.(readDeadlineTracker); ok {
		return context.WithValue(ctx, readDeadlineKey{}, tracker)
	}
	return ctx
}

// readDeadlineTrackerFrom returns the tracker stashed by
// withReadDeadlineTracker.
func readDeadlineTrackerFrom(ctx context.Context) (readDeadlineTracker, bool) {
	tracker, ok := ctx.Value(readDeadlineKey{}).(readDeadlineTracker)
	return tracker, ok
}

// declaresRequestBody reports whether the request declares a body. It mirrors
// the API's rule: ContentLength -1 (an upload of unknown length) is a declared
// body, and the bound is about the connection's cleanup, not about what a
// handler chooses to read.
func declaresRequestBody(r *http.Request) bool {
	return r.ContentLength != 0 || len(r.TransferEncoding) > 0
}

// historyBodyDeadline resolves the read deadline for a body-bearing request to
// the anonymous history route.
//
// When the connection's tracker knows its deadline, the bound is
// min(now+5s, that deadline). net/http started the global deadline at accept
// time, so that is what actually remains; a fresh 5s after slow headers would
// otherwise extend a nearly spent budget.
//
// Without a tracker (a direct handler call, a synthetic recorder) the documented
// header bound is the fallback: the headers take at most config.ReadHeaderTimeout,
// so at least readTimeout-config.ReadHeaderTimeout of the global budget remains.
func historyBodyDeadline(ctx context.Context, now time.Time, readTimeout time.Duration) time.Time {
	deadline := now.Add(api.PublicHistoryBodyReadTimeout)
	if tracker, ok := readDeadlineTrackerFrom(ctx); ok {
		if current := tracker.ReadDeadline(); !current.IsZero() {
			if current.Before(deadline) {
				return current
			}
			return deadline
		}
	}
	if readTimeout > 0 {
		if remaining := readTimeout - config.ReadHeaderTimeout; remaining < api.PublicHistoryBodyReadTimeout {
			deadline = now.Add(remaining)
		}
	}
	return deadline
}

// withHistoryBodyBound applies the anonymous history route's body-cleanup bound
// in the daemon's outer handler, before its mux. The mux answers a dot segment,
// a duplicate slash or a percent-encoded spelling with its own redirect (or
// 404/401/204) before the API handler runs, and api.Handler's own guard only
// covers requests that reach it, so a bound living only there leaves exactly
// those spellings on the server's global read timeout — configurable up to ten
// minutes (§4.4, D9.3).
//
// The deadline is capped at the connection's actual remaining read deadline when
// the tracker knows it (see historyBodyDeadline); it is deliberately left armed,
// because it has to outlive the handler to bound the server's drain of an unread
// body. Connection: close says the connection will not be reused. A bodyless
// request is untouched.
//
// The request is marked for api.MarkPublicHistoryBodyBound so api.Handler's
// nested guard does not re-arm a fresh 5s over the capped deadline.
func withHistoryBodyBound(next http.Handler, readTimeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The body check comes first: it is a field read, while the matcher
		// cleans and splits the path. Every unrelated anonymous request reaches
		// this handler, and only a body-bearing one needs the route looked up.
		if declaresRequestBody(r) && api.IsPublicHistoryPath(r.URL.EscapedPath()) {
			w.Header().Set("Connection", "close")
			// ErrNotSupported (an in-process recorder, for example) only means
			// this connection cannot carry the bound; the answer is still
			// written.
			_ = http.NewResponseController(w).SetReadDeadline(historyBodyDeadline(r.Context(), time.Now(), readTimeout))
			r = api.MarkPublicHistoryBodyBound(r)
		}
		next.ServeHTTP(w, r)
	})
}
