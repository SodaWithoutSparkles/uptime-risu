package cli

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// TestWithHistoryBodyBoundBodyFirst pins the outer handler's admission order: a
// request that declares no body is answered without touching the path at all,
// and a body-declaring request on a path that is not the history route is
// returned untouched. The long path makes the order observable: matching it
// first would split thousands of segments on every unrelated request, while a
// bodyless or body-declaring non-history request now pays nothing for the
// matcher.
func TestWithHistoryBodyBoundBodyFirst(t *testing.T) {
	longHistoryPath := "/api/v1/status/x/history/" + strings.Repeat("a/", 2048)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	h := withHistoryBodyBound(next, config.DefaultReadTimeout)

	t.Run("body-declaring non-history request is untouched", func(t *testing.T) {
		rec := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		req := historyBoundRequest(http.MethodPost, longHistoryPath, true, nil)
		if req.ContentLength == 0 {
			t.Fatal("request does not declare a body")
		}

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
		if got := rec.Header().Get("Connection"); got == "close" {
			t.Error("Connection = close on a path that is not the history route")
		}
		if deadlines := rec.recordedRead(); len(deadlines) != 0 {
			t.Errorf("read deadlines = %v, want none on a path that is not the history route", deadlines)
		}
	})

	t.Run("bodyless request never matches the path", func(t *testing.T) {
		// The route spelled exactly, so the only reason to skip the matcher is
		// the missing body.
		rec := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		h.ServeHTTP(rec, historyBoundRequest(http.MethodGet, "/api/v1/status/x/history", false, nil))

		if got := rec.Header().Get("Connection"); got == "close" {
			t.Error("Connection = close on a bodyless request")
		}
		if deadlines := rec.recordedRead(); len(deadlines) != 0 {
			t.Errorf("read deadlines = %v, want none on a bodyless request", deadlines)
		}
	})
}

// TestWithHistoryBodyBoundSkipsMatcherAllocations complements the order test
// above with bytes: the long non-history path used to allocate one slice entry
// per segment before the body check, on every unrelated anonymous request. With
// the body check first, the matcher is never called. The threshold is far above
// the bounded split's fixed slice and far below the unbounded split's
// per-segment cost.
func TestWithHistoryBodyBoundSkipsMatcherAllocations(t *testing.T) {
	longPath := "/api/v1/status/x/history/" + strings.Repeat("a/", 2048)
	h := withHistoryBodyBound(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), config.DefaultReadTimeout)
	rec := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := historyBoundRequest(http.MethodPost, longPath, true, nil)

	const (
		runs          = 100
		maxBytesPerOp = 4096
	)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < runs; i++ {
		h.ServeHTTP(rec, req)
	}
	runtime.ReadMemStats(&after)
	perOp := (after.TotalAlloc - before.TotalAlloc) / runs
	if perOp > maxBytesPerOp {
		t.Errorf("withHistoryBodyBound allocated %d bytes per unrelated request, want at most %d: the body check must come first",
			perOp, maxBytesPerOp)
	}
}
