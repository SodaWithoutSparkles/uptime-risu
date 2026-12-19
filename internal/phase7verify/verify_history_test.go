package phase7verify

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

type hourlyDoc struct {
	Resource struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	} `json:"resource"`
	Window struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"window"`
	Resolution string `json:"resolution"`
	Bucket     int64  `json:"bucket_seconds"`
	Buckets    []struct {
		From           string `json:"from"`
		To             string `json:"to"`
		UpSeconds      int64  `json:"up_seconds"`
		DownSeconds    int64  `json:"down_seconds"`
		UnknownSeconds int64  `json:"unknown_seconds"`
		MaxGapSeconds  int64  `json:"max_gap_seconds"`
		Observations   int64  `json:"observations"`
	} `json:"buckets"`
	Availability *float64 `json:"availability"`
	Covered      int64    `json:"covered_seconds"`
	Coverage     float64  `json:"coverage"`
	MaxGap       int64    `json:"max_observation_gap_seconds"`
	Observations int64    `json:"observations"`
}

type errorDoc struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// TestVerifyHourlyAlignedArithmetic re-derives the whole hourly document from
// the seeded rows without using the fix round's expected values.
func TestVerifyHourlyAlignedArithmetic(t *testing.T) {
	db := openVerifyStore(t)
	ctx := context.Background()
	seed := []store.Rollup{
		{ResourceKind: model.KindMonitor, ResourceID: "m", BucketStart: at(0), BucketSeconds: 3600,
			UpSeconds: 1234, DownSeconds: 567, UnknownSeconds: 1799, MaxGapSeconds: 12, Observations: 34},
		{ResourceKind: model.KindMonitor, ResourceID: "m", BucketStart: at(time.Hour), BucketSeconds: 3600,
			UpSeconds: 2000, DownSeconds: 100, UnknownSeconds: 1500, MaxGapSeconds: 77, Observations: 56},
	}
	if err := db.WriteRollups(ctx, seed); err != nil {
		t.Fatalf("seed rollups: %v", err)
	}
	srv := newVerifyAPI(t, db)
	status, body := get(t, srv.Handler(),
		"/api/v1/history?kind=monitor&resource=m&resolution=hourly&from=2026-10-20T00:00:00Z&to=2026-10-20T02:00:00Z")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body=%s", status, body)
	}
	var doc hourlyDoc
	decodeJSON(t, body, &doc)
	if doc.Resolution != "hourly" || doc.Bucket != 3600 {
		t.Fatalf("resolution/bucket = %q/%d, want hourly/3600", doc.Resolution, doc.Bucket)
	}
	if len(doc.Buckets) != 2 {
		t.Fatalf("buckets = %d, want 2", len(doc.Buckets))
	}
	for i, want := range seed {
		got := doc.Buckets[i]
		if got.From != store.FormatTime(want.BucketStart) ||
			got.To != store.FormatTime(want.BucketStart.Add(time.Hour)) {
			t.Errorf("bucket %d span = %s..%s", i, got.From, got.To)
		}
		if got.UpSeconds != want.UpSeconds || got.DownSeconds != want.DownSeconds ||
			got.UnknownSeconds != want.UnknownSeconds || got.MaxGapSeconds != want.MaxGapSeconds ||
			got.Observations != want.Observations {
			t.Errorf("bucket %d = %+v, want %+v", i, got, want)
		}
	}
	var up, down, obs, gap int64
	for _, b := range seed {
		up += b.UpSeconds
		down += b.DownSeconds
		obs += b.Observations
		gap = max(gap, b.MaxGapSeconds)
	}
	if doc.Covered != up+down {
		t.Errorf("covered = %d, want %d", doc.Covered, up+down)
	}
	if doc.Availability == nil || math.Abs(*doc.Availability-float64(up)/float64(up+down)) > 1e-12 {
		t.Errorf("availability = %v, want %f", doc.Availability, float64(up)/float64(up+down))
	}
	if math.Abs(doc.Coverage-float64(up+down)/7200) > 1e-12 {
		t.Errorf("coverage = %v, want %f", doc.Coverage, float64(up+down)/7200)
	}
	if doc.MaxGap != gap || doc.Observations != obs {
		t.Errorf("gap/observations = %d/%d, want %d/%d", doc.MaxGap, doc.Observations, gap, obs)
	}
}

func TestVerifyHourlyRejectsUnalignedWindow(t *testing.T) {
	db := openVerifyStore(t)
	if err := db.WriteRollups(context.Background(), []store.Rollup{{
		ResourceKind: model.KindMonitor, ResourceID: "m",
		BucketStart: at(time.Hour), BucketSeconds: 3600, UpSeconds: 3600,
	}}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	srv := newVerifyAPI(t, db)
	for _, window := range []string{
		"from=2026-10-20T00:30:00Z&to=2026-10-20T01:30:00Z",
		"from=2026-10-20T00:00:00Z&to=2026-10-20T01:30:00Z",
		"from=2026-10-20T00:00:00Z&to=2026-10-20T01:00:01Z",
	} {
		status, body := get(t, srv.Handler(),
			"/api/v1/history?kind=monitor&resource=m&resolution=hourly&"+window)
		if status != http.StatusBadRequest {
			t.Errorf("window %s: status = %d, want 400; body=%s", window, status, body)
		}
	}
}

func TestVerifyHourlyRejectsCorruptGrid(t *testing.T) {
	db := openVerifyStore(t)
	if err := db.WriteRollups(context.Background(), []store.Rollup{
		{ResourceKind: model.KindMonitor, ResourceID: "m", BucketStart: at(0), BucketSeconds: 3600, UpSeconds: 3600},
		{ResourceKind: model.KindMonitor, ResourceID: "m", BucketStart: at(time.Hour), BucketSeconds: 1800, UpSeconds: 1800},
	}); err != nil {
		t.Fatalf("seed mixed widths: %v", err)
	}
	srv := newVerifyAPI(t, db)
	status, body := get(t, srv.Handler(),
		"/api/v1/history?kind=monitor&resource=m&resolution=hourly&from=2026-10-20T00:00:00Z&to=2026-10-20T02:00:00Z")
	if status != http.StatusBadRequest {
		t.Errorf("mixed widths: status = %d, want 400; body=%s", status, body)
	}

	db2 := openVerifyStore(t)
	if err := db2.WriteRollups(context.Background(), []store.Rollup{
		{ResourceKind: model.KindMonitor, ResourceID: "m", BucketStart: at(0), BucketSeconds: 3600, UpSeconds: 3600},
		{ResourceKind: model.KindMonitor, ResourceID: "m", BucketStart: at(90 * time.Minute), BucketSeconds: 3600, UpSeconds: 3600},
	}); err != nil {
		t.Fatalf("seed off-grid: %v", err)
	}
	srv2 := newVerifyAPI(t, db2)
	status, body = get(t, srv2.Handler(),
		"/api/v1/history?kind=monitor&resource=m&resolution=hourly&from=2026-10-20T00:00:00Z&to=2026-10-20T03:00:00Z")
	if status != http.StatusBadRequest {
		t.Errorf("off-grid: status = %d, want 400; body=%s", status, body)
	}
}

// TestVerifyHourlyEmptyTierUnalignedIs200 records the one exception to
// "unaligned is 400": with no warm rows there is no stored grid to align to, so
// the handler treats the window as vacuously aligned and answers 200.
func TestVerifyHourlyEmptyTierUnalignedIs200(t *testing.T) {
	srv := newVerifyAPI(t, openVerifyStore(t))
	status, body := get(t, srv.Handler(),
		"/api/v1/history?kind=monitor&resource=m&resolution=hourly&from=2026-10-20T00:30:00Z&to=2026-10-20T01:30:00Z")
	if status != http.StatusOK {
		t.Fatalf("empty warm tier, unaligned window: status = %d, want 200; body=%s", status, body)
	}
	var doc hourlyDoc
	decodeJSON(t, body, &doc)
	if doc.Bucket != 0 || len(doc.Buckets) != 0 || doc.Covered != 0 {
		t.Errorf("empty response = bucket %d, %d rows, covered %d", doc.Bucket, len(doc.Buckets), doc.Covered)
	}
}

func TestVerifyHourlyRejectsMoreThan2000(t *testing.T) {
	db := openVerifyStore(t)
	rows := make([]store.Rollup, 2001)
	for i := range rows {
		rows[i] = store.Rollup{
			ResourceKind: model.KindMonitor, ResourceID: "m",
			BucketStart: at(time.Duration(i) * time.Hour), BucketSeconds: 3600, UpSeconds: 3600,
		}
	}
	if err := db.WriteRollups(context.Background(), rows); err != nil {
		t.Fatalf("seed 2001 buckets: %v", err)
	}
	srv := newVerifyAPI(t, db)
	status, body := get(t, srv.Handler(),
		fmt.Sprintf("/api/v1/history?kind=monitor&resource=m&resolution=hourly&from=%s&to=%s",
			store.FormatTime(at(0)), store.FormatTime(at(2001*time.Hour))))
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body=%s", status, body)
	}
	var doc errorDoc
	decodeJSON(t, body, &doc)
	if doc.Error.Type != "window_too_large" {
		t.Errorf("error type = %q, want window_too_large", doc.Error.Type)
	}
}

func TestVerifyHourlyInvisibleResourceIs404BothModes(t *testing.T) {
	db := openVerifyStore(t)
	// Rows exist for both resources; the scope simply hides them.
	if err := db.WriteRollups(context.Background(), []store.Rollup{
		{ResourceKind: model.KindMonitor, ResourceID: "m", BucketStart: at(0), BucketSeconds: 3600, UpSeconds: 3600},
		{ResourceKind: model.KindGroup, ResourceID: "g", BucketStart: at(0), BucketSeconds: 3600, UpSeconds: 3600},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	srv := apiWithScope(t, db, authz.Scope{Resources: map[authz.ResourceRef]bool{}})
	for _, tc := range []struct{ kind, id string }{{"monitor", "m"}, {"group", "g"}} {
		for _, res := range []string{"", "resolution=auto&", "resolution=hourly&"} {
			status, body := get(t, srv.Handler(),
				fmt.Sprintf("/api/v1/history?kind=%s&resource=%s&%sfrom=2026-10-20T00:00:00Z&to=2026-10-20T01:00:00Z",
					tc.kind, tc.id, res))
			if status != http.StatusNotFound {
				t.Errorf("%s/%s mode %q: status = %d, want 404; body=%s", tc.kind, tc.id, res, status, body)
			}
		}
	}
}
