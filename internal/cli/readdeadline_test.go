package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// fakeReadDeadlineTracker is a connection tracker with a fixed deadline.
type fakeReadDeadlineTracker struct {
	deadline time.Time
}

func (f fakeReadDeadlineTracker) ReadDeadline() time.Time { return f.deadline }

// historyBoundRequest builds a request for the middleware tests. A non-nil body
// declares one, and a non-nil tracker is carried in the request context exactly
// as withReadDeadlineTracker puts it there.
func historyBoundRequest(method, target string, body bool, tracker *time.Time) *http.Request {
	var reader io.Reader
	if body {
		reader = strings.NewReader(`{"probe":1}`)
	}
	r := httptest.NewRequest(method, target, reader)
	if tracker != nil {
		r = r.WithContext(context.WithValue(r.Context(), readDeadlineKey{},
			fakeReadDeadlineTracker{deadline: *tracker}))
	}
	return r
}

// serveHistoryBound runs the middleware over a recording writer and returns the
// writer plus the instant the request started.
func serveHistoryBound(t *testing.T, req *http.Request, readTimeout time.Duration) (*readDeadlineRecorder, time.Time) {
	t.Helper()
	h := withHistoryBodyBound(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), readTimeout)
	rec := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	before := time.Now()
	h.ServeHTTP(rec, req)
	return rec, before
}

// TestWithHistoryBodyBoundDeadline covers the cli middleware's cap rule. A
// body-bearing request to the anonymous history route is bounded at
// min(now+5s, the connection's current read deadline): the connection's value is
// what actually remains of the global read timeout, so using it is what stops a
// slow header read from gaining a fresh five seconds. Without a tracker the
// documented header bound is the fallback, and an unbound path or a bodyless
// request is untouched.
func TestWithHistoryBodyBoundDeadline(t *testing.T) {
	const historyPath = "/api/v1/status/x/history"

	t.Run("connection deadline earlier than the fresh budget wins", func(t *testing.T) {
		early := time.Now().Add(700 * time.Millisecond)
		rec, _ := serveHistoryBound(t,
			historyBoundRequest(http.MethodGet, historyPath, true, &early),
			config.DefaultReadTimeout)

		if got := rec.Header().Get("Connection"); got != "close" {
			t.Errorf("Connection = %q, want close", got)
		}
		deadlines := rec.recordedRead()
		if len(deadlines) != 1 {
			t.Fatalf("read deadlines = %v, want exactly one", deadlines)
		}
		if !deadlines[0].Equal(early) {
			t.Errorf("read deadline = %s, want the connection's %s", deadlines[0], early)
		}
	})

	t.Run("connection deadline later than the fresh budget leaves 5s", func(t *testing.T) {
		later := time.Now().Add(time.Minute)
		rec, before := serveHistoryBound(t,
			historyBoundRequest(http.MethodGet, historyPath, true, &later),
			config.DefaultReadTimeout)

		deadlines := rec.recordedRead()
		if len(deadlines) != 1 {
			t.Fatalf("read deadlines = %v, want exactly one", deadlines)
		}
		if until := deadlines[0].Sub(before); until < 4*time.Second || until > 6*time.Second {
			t.Errorf("read deadline is %s away, want about 5s", until)
		}
	})

	t.Run("zero connection deadline falls back to the config cap", func(t *testing.T) {
		zero := time.Time{}
		readTimeout := config.ReadHeaderTimeout + 2*time.Second
		rec, before := serveHistoryBound(t,
			historyBoundRequest(http.MethodGet, historyPath, true, &zero),
			readTimeout)

		deadlines := rec.recordedRead()
		if len(deadlines) != 1 {
			t.Fatalf("read deadlines = %v, want exactly one", deadlines)
		}
		cap := before.Add(readTimeout - config.ReadHeaderTimeout)
		if until := deadlines[0].Sub(before); until <= 0 || until > cap.Add(250*time.Millisecond).Sub(before) {
			t.Errorf("read deadline is %s away, want no later than %s (the documented header bound)",
				until, cap.Sub(before))
		}
	})

	t.Run("no tracker falls back to the fresh budget", func(t *testing.T) {
		rec, before := serveHistoryBound(t,
			historyBoundRequest(http.MethodGet, historyPath, true, nil),
			config.DefaultReadTimeout)

		deadlines := rec.recordedRead()
		if len(deadlines) != 1 {
			t.Fatalf("read deadlines = %v, want exactly one", deadlines)
		}
		if until := deadlines[0].Sub(before); until < 4*time.Second || until > 6*time.Second {
			t.Errorf("read deadline is %s away, want about 5s", until)
		}
	})

	t.Run("unbound path is untouched", func(t *testing.T) {
		early := time.Now().Add(700 * time.Millisecond)
		rec, _ := serveHistoryBound(t,
			historyBoundRequest(http.MethodGet, "/api/v1/state", true, &early),
			config.DefaultReadTimeout)

		if got := rec.Header().Get("Connection"); got == "close" {
			t.Error("Connection = close on an unbound path")
		}
		if deadlines := rec.recordedRead(); len(deadlines) != 0 {
			t.Errorf("read deadlines = %v, want none on an unbound path", deadlines)
		}
	})

	t.Run("bodyless history request is untouched", func(t *testing.T) {
		early := time.Now().Add(700 * time.Millisecond)
		rec, _ := serveHistoryBound(t,
			historyBoundRequest(http.MethodGet, historyPath, false, &early),
			config.DefaultReadTimeout)

		if got := rec.Header().Get("Connection"); got == "close" {
			t.Error("Connection = close on a bodyless request")
		}
		if deadlines := rec.recordedRead(); len(deadlines) != 0 {
			t.Errorf("read deadlines = %v, want none on a bodyless request", deadlines)
		}
	})

	t.Run("cleaned spelling carries the cap", func(t *testing.T) {
		early := time.Now().Add(700 * time.Millisecond)
		rec, _ := serveHistoryBound(t,
			historyBoundRequest(http.MethodGet, "/api/v1/status/x/../x/history", true, &early),
			config.DefaultReadTimeout)

		deadlines := rec.recordedRead()
		if len(deadlines) != 1 {
			t.Fatalf("read deadlines = %v, want exactly one", deadlines)
		}
		if !deadlines[0].Equal(early) {
			t.Errorf("read deadline = %s, want the connection's %s", deadlines[0], early)
		}
	})

	// An escaped slash is one router segment, so /api/v1/status/a%2Fb/history
	// reaches the history handler. The matcher splits the escaped path, so this
	// spelling takes the same capped bound as an unescaped id.
	t.Run("escaped slash in the id carries the cap", func(t *testing.T) {
		early := time.Now().Add(700 * time.Millisecond)
		req := historyBoundRequest(http.MethodGet, "/api/v1/status/a%2Fb/history", true, &early)
		if got := req.URL.EscapedPath(); got != "/api/v1/status/a%2Fb/history" {
			t.Fatalf("escaped path = %q, want the encoded slash preserved", got)
		}
		rec, _ := serveHistoryBound(t, req, config.DefaultReadTimeout)

		if got := rec.Header().Get("Connection"); got != "close" {
			t.Errorf("Connection = %q, want close", got)
		}
		deadlines := rec.recordedRead()
		if len(deadlines) != 1 {
			t.Fatalf("read deadlines = %v, want exactly one", deadlines)
		}
		if !deadlines[0].Equal(early) {
			t.Errorf("read deadline = %s, want the connection's %s", deadlines[0], early)
		}
	})

	// The other spellings the router cleans or decodes still reach the route and
	// must carry the cap: a percent-encoded route literal, duplicate slashes and
	// a trailing slash.
	for _, target := range []string{
		"/api/v1/status/a%2Fb/%68istory",
		"/api/v1/status//a%2Fb//history",
		"/api/v1/status/a%2Fb/history/",
	} {
		t.Run("escaped slash spelling "+target, func(t *testing.T) {
			early := time.Now().Add(700 * time.Millisecond)
			rec, _ := serveHistoryBound(t,
				historyBoundRequest(http.MethodGet, target, true, &early),
				config.DefaultReadTimeout)

			deadlines := rec.recordedRead()
			if len(deadlines) != 1 {
				t.Fatalf("read deadlines = %v, want exactly one", deadlines)
			}
			if !deadlines[0].Equal(early) {
				t.Errorf("read deadline = %s, want the connection's %s", deadlines[0], early)
			}
		})
	}

	// A path that is not the route stays untouched however it is escaped.
	for _, target := range []string{"/api/v1/status/a%2Fb", "/api/v1/status/a%2Fb/history/extra"} {
		t.Run("escaped non-route "+target, func(t *testing.T) {
			early := time.Now().Add(700 * time.Millisecond)
			rec, _ := serveHistoryBound(t,
				historyBoundRequest(http.MethodGet, target, true, &early),
				config.DefaultReadTimeout)

			if deadlines := rec.recordedRead(); len(deadlines) != 0 {
				t.Errorf("read deadlines = %v, want none", deadlines)
			}
			if got := rec.Header().Get("Connection"); got == "close" {
				t.Error("Connection = close on a path that is not the route")
			}
		})
	}
}

// stubListener is a minimal net.Listener for the wrapper's tests.
type stubListener struct {
	conn   net.Conn
	err    error
	closed bool
}

func (l *stubListener) Accept() (net.Conn, error) {
	if l.err != nil {
		return nil, l.err
	}
	return l.conn, nil
}

func (l *stubListener) Close() error {
	l.closed = true
	return nil
}

func (l *stubListener) Addr() net.Addr { return &net.TCPAddr{} }

// TestTrackingListener covers the connection wrapper: Accept returns a conn that
// reports its read deadline, the recorded deadline is delegated to the real
// conn, Accept errors propagate unchanged, and Close reaches the embedded
// listener.
func TestTrackingListener(t *testing.T) {
	t.Run("accept wraps and records", func(t *testing.T) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		listener := trackingListener{Listener: &stubListener{conn: server}}
		conn, err := listener.Accept()
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		defer conn.Close()

		tracker, ok := conn.(readDeadlineTracker)
		if !ok {
			t.Fatal("accepted conn does not report its read deadline")
		}
		if got := tracker.ReadDeadline(); !got.IsZero() {
			t.Errorf("read deadline before any arming = %s, want the zero time", got)
		}

		deadline := time.Now().Add(-time.Second)
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		if got := tracker.ReadDeadline(); !got.Equal(deadline) {
			t.Errorf("recorded deadline = %s, want %s", got, deadline)
		}

		// The deadline was delegated: a read past it fails with a timeout.
		var buf [1]byte
		_, err = conn.Read(buf[:])
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Errorf("read after the deadline = %v, want a timeout", err)
		}
	})

	t.Run("accept error propagates", func(t *testing.T) {
		want := errors.New("accept failed")
		listener := trackingListener{Listener: &stubListener{err: want}}
		if _, err := listener.Accept(); !errors.Is(err, want) {
			t.Errorf("Accept error = %v, want %v", err, want)
		}
	})

	t.Run("close reaches the embedded listener", func(t *testing.T) {
		embedded := &stubListener{}
		listener := trackingListener{Listener: embedded}
		if err := listener.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !embedded.closed {
			t.Error("Close did not reach the embedded listener")
		}
	})
}

// halfCloseConn is a net.Conn that also half-closes its write side, the way a
// *net.TCPConn does. It records the call so forwarding is observable.
type halfCloseConn struct {
	net.Conn
	closeWrites int
	closeReads  int
	writeErr    error
	readErr     error
}

func (c *halfCloseConn) CloseWrite() error {
	c.closeWrites++
	return c.writeErr
}

func (c *halfCloseConn) CloseRead() error {
	c.closeReads++
	return c.readErr
}

// TestTrackingConnHalfClose covers the optional half-close interfaces of the
// connection wrapper. net/http checks the accepted connection for CloseWrite
// when it answers a request whose body was not consumed: without the method on
// trackingConn the type assertion fails on the wrapper and the server cannot
// send FIN before the final RST, so a client still uploading can lose the
// response. The wrapper forwards when the socket supports it and does nothing
// when it does not.
func TestTrackingConnHalfClose(t *testing.T) {
	writeErr := errors.New("close write failed")
	readErr := errors.New("close read failed")

	t.Run("forwards half-close when the conn supports it", func(t *testing.T) {
		underlying := &halfCloseConn{writeErr: writeErr, readErr: readErr}
		conn := &trackingConn{Conn: underlying}

		if err := conn.CloseWrite(); !errors.Is(err, writeErr) {
			t.Errorf("CloseWrite error = %v, want %v", err, writeErr)
		}
		if underlying.closeWrites != 1 {
			t.Errorf("CloseWrite calls on the conn = %d, want 1", underlying.closeWrites)
		}
		if err := conn.CloseRead(); !errors.Is(err, readErr) {
			t.Errorf("CloseRead error = %v, want %v", err, readErr)
		}
		if underlying.closeReads != 1 {
			t.Errorf("CloseRead calls on the conn = %d, want 1", underlying.closeReads)
		}
	})

	t.Run("no-op when the conn has no half-close", func(t *testing.T) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		conn := &trackingConn{Conn: server}
		if err := conn.CloseWrite(); err != nil {
			t.Errorf("CloseWrite on a pipe = %v, want nil", err)
		}
		if err := conn.CloseRead(); err != nil {
			t.Errorf("CloseRead on a pipe = %v, want nil", err)
		}
		// A no-op must leave the connection usable.
		go func() { _, _ = client.Write([]byte("x")) }()
		var buf [1]byte
		if _, err := conn.Read(buf[:]); err != nil {
			t.Errorf("read after a no-op half-close = %v, want the byte", err)
		}
	})
}

// TestTrackingListenerCarriesServerDeadline is the wiring proof: the wrapped
// listener and ConnContext make the server's actual read deadline visible to a
// handler, and Serve still shuts down normally.
//
// The request declares a body on purpose. net/http clears the read deadline
// before running a handler whose request has no unread body (the background
// read that detects a client disconnect needs no deadline), but a body-bearing
// request keeps the global deadline armed until its body is consumed — which is
// exactly the case the history bound protects.
func TestTrackingListenerCarriesServerDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	const readTimeout = 30 * time.Second
	got := make(chan time.Time, 1)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tracker, ok := readDeadlineTrackerFrom(r.Context())
			if !ok {
				got <- time.Time{}
			} else {
				got <- tracker.ReadDeadline()
			}
			w.WriteHeader(http.StatusNoContent)
		}),
		ConnContext:       withReadDeadlineTracker,
		ReadHeaderTimeout: config.ReadHeaderTimeout,
		ReadTimeout:       readTimeout,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(trackingListener{Listener: ln}) }()
	t.Cleanup(func() { _ = srv.Close() })

	resp, err := http.Post("http://"+ln.Addr().String()+"/", "text/plain", strings.NewReader("hello"))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}

	deadline := <-got
	if deadline.IsZero() {
		t.Fatal("the handler saw no read deadline for its connection")
	}
	if until := time.Until(deadline); until <= 0 || until > readTimeout {
		t.Errorf("observed deadline is %s away, want within (0, %s]", until, readTimeout)
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		t.Errorf("Serve returned %v, want http.ErrServerClosed", err)
	}
}

// TestNewHTTPServerInstallsConnContext pins the server wiring the tracker needs:
// ConnContext is what carries the wrapped conn into the request.
func TestNewHTTPServerInstallsConnContext(t *testing.T) {
	srv := newHTTPServer(networkingTestConfig(30*time.Second, time.Minute), http.NotFoundHandler())
	if srv.ConnContext == nil {
		t.Fatal("ConnContext is nil, want withReadDeadlineTracker")
	}
	ctx := srv.ConnContext(context.Background(), &trackingConn{Conn: nil})
	if _, ok := readDeadlineTrackerFrom(ctx); !ok {
		t.Error("ConnContext did not carry the tracking conn into the request context")
	}
}
