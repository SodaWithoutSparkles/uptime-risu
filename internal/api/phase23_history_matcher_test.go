package api

import (
	"net/http"
	"net/http/httptest"
	"path"
	"runtime"
	"strings"
	"testing"
)

// TestIsPublicHistoryPathLongPath covers the matcher's behaviour on paths far
// longer than the route. A path whose first six segments are exactly the route
// still is not the route when more segments follow, and neither is a long
// unrelated path. The cleaner spellings of the route itself stay matches, so the
// rejection is about the segment count and not about the prefix.
func TestIsPublicHistoryPathLongPath(t *testing.T) {
	const long = 2048

	historyRoute := "/api/v1/status/x/history"
	cases := []struct {
		name string
		path string
		want bool
	}{
		{
			name: "the route followed by many segments",
			path: historyRoute + "/" + strings.Repeat("a/", long),
			want: false,
		},
		{
			name: "a very long unrelated path",
			path: "/" + strings.Repeat("unrelated-segment/", long),
			want: false,
		},
		{
			name: "the route itself is the control",
			path: historyRoute,
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPublicHistoryPath(tc.path); got != tc.want {
				t.Errorf("IsPublicHistoryPath(%d bytes) = %v, want %v", len(tc.path), got, tc.want)
			}
		})
	}
}

// TestIsPublicHistoryPathBoundedSplit measures the allocation of one long-path
// rejection. The path cleaner leaves an already clean path alone, so before the
// split was bounded the only allocation was one slice entry per segment; on a
// path of thousands of segments that is tens of kilobytes per unrelated request,
// paid before the body check at the outer handler. The bound is the route's fixed
// segment count, so the bytes per call must not grow with the path.
//
// The threshold is far above the bounded split's one small slice (and stays far
// below the unbounded split's per-segment cost) so the assertion is about the
// growth, not about a particular allocator call.
func TestIsPublicHistoryPathBoundedSplit(t *testing.T) {
	longPath := "/api/v1/status/x/history/" + strings.Repeat("a/", 2048)
	// Non-vacuous sanity: this really is a many-segment path.
	if segments := len(strings.Split(path.Clean(longPath), "/")); segments <= 6 {
		t.Fatalf("cleaned path has %d segments, want more than 6", segments)
	}
	if IsPublicHistoryPath(longPath) {
		t.Fatal("long path accepted, want rejected")
	}

	const (
		runs          = 100
		maxBytesPerOp = 4096
	)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < runs; i++ {
		IsPublicHistoryPath(longPath)
	}
	runtime.ReadMemStats(&after)
	perOp := (after.TotalAlloc - before.TotalAlloc) / runs
	if perOp > maxBytesPerOp {
		t.Errorf("IsPublicHistoryPath allocated %d bytes per long-path call, want at most %d: the split must be bounded",
			perOp, maxBytesPerOp)
	}
}

// BenchmarkIsPublicHistoryPathLongPath documents the cost of rejecting an
// unrelated long path. The bounded split keeps it at one fixed-size slice
// instead of one entry per segment.
func BenchmarkIsPublicHistoryPathLongPath(b *testing.B) {
	longPath := "/api/v1/status/x/history/" + strings.Repeat("a/", 2048)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if IsPublicHistoryPath(longPath) {
			b.Fatal("long path accepted, want rejected")
		}
	}
}

// TestBoundPublicHistoryBodyBodyFirst pins the API layer's admission order, the
// same rule as the daemon's outer handler: a request that declares no body is
// rejected without touching the path, and a body-declaring request on a path
// that is not the history route is left untouched. boundPublicHistoryBody runs
// on every request api.Handler sees, so a bodyless unrelated request must not
// pay for a path split.
func TestBoundPublicHistoryBodyBodyFirst(t *testing.T) {
	t.Run("bodyless request never matches the path", func(t *testing.T) {
		rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
		// The route spelled exactly, so the only reason to skip the matcher is
		// the missing body.
		req := httptest.NewRequest(http.MethodGet, "/api/v1/status/x/history", nil)

		if boundPublicHistoryBody(rec, req, 0) {
			t.Fatal("bodyless request was bounded, want untouched")
		}
		if got := rec.Header().Get("Connection"); got != "" {
			t.Errorf("Connection = %q, want none on a bodyless request", got)
		}
		if deadlines := rec.recordedRead(); len(deadlines) != 0 {
			t.Errorf("read deadlines = %v, want none on a bodyless request", deadlines)
		}
	})

	t.Run("body-declaring non-history request is untouched", func(t *testing.T) {
		rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
		longPath := "/api/v1/status/x/history/" + strings.Repeat("a/", 2048)
		req := httptest.NewRequest(http.MethodPost, longPath, strings.NewReader(`{}`))
		if req.ContentLength == 0 {
			t.Fatal("request does not declare a body")
		}

		if boundPublicHistoryBody(rec, req, 0) {
			t.Fatal("non-history request was bounded, want untouched")
		}
		if got := rec.Header().Get("Connection"); got != "" {
			t.Errorf("Connection = %q, want none on a path that is not the history route", got)
		}
		if deadlines := rec.recordedRead(); len(deadlines) != 0 {
			t.Errorf("read deadlines = %v, want none on a path that is not the history route", deadlines)
		}
	})
}

// TestBoundPublicHistoryBodySkipsMatcherAllocations complements the order test
// with allocations: before the body check came first, every bodyless request
// with a long path allocated the matcher's segment slice (one slice, still one
// allocation even with a bounded split). With the body check first the function
// is a field read and a return, so it allocates nothing at all. A count of zero
// is therefore the observable proof that the matcher was never reached.
func TestBoundPublicHistoryBodySkipsMatcherAllocations(t *testing.T) {
	longPath := "/api/v1/status/x/history/" + strings.Repeat("a/", 2048)
	rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodGet, longPath, nil)
	if req.ContentLength != 0 || len(req.TransferEncoding) > 0 {
		t.Fatal("request declares a body")
	}

	allocs := testing.AllocsPerRun(1000, func() {
		if boundPublicHistoryBody(rec, req, 0) {
			t.Fatal("bodyless request was bounded, want untouched")
		}
	})
	if allocs != 0 {
		t.Errorf("boundPublicHistoryBody allocated %v times per bodyless long-path call, want 0: the body check must come first", allocs)
	}
}
