package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// openHistoryStore opens a real store for the hourly tests: the warm-tier read
// is a SQL query (D-RUP), so the handler is driven against rows it can actually
// read back rather than a hand-shaped fake.
func openHistoryStore(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "risu.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// hourlyWindowQuery is a whole-hour window (2026-10-19T00:00–01:00Z) for the
// resolution=hourly tests: the warm tier's buckets are 1h, and an hourly query
// must tile the bucket grid, so a sub-hour window is a 400 rather than a
// silently shifted answer.
const hourlyWindowQuery = "from=2026-10-19T00:00:00Z&to=2026-10-19T01:00:00Z"

// TestHistoryHourlyFromRollups drives resolution=hourly against seeded rollup
// rows and pins the whole document: bucket projection, up/(up+down)
// availability, UNKNOWN excluded from the denominator and coverage, the longest
// bucket gap and the summed observation count (D-RUP, §8.3.1).
func TestHistoryHourlyFromRollups(t *testing.T) {
	db := openHistoryStore(t)
	ctx := context.Background()

	// Two one-hour buckets, each with 1800 UNKNOWN seconds: the availability
	// quotient must see 2700 up of 3600 covered (0.75) and coverage must see
	// 3600 covered of the 7200-second window (0.5), not 1.0.
	err := db.WriteRollups(ctx, []store.Rollup{
		{
			ResourceKind: model.KindMonitor, ResourceID: "api",
			BucketStart: historyBase, BucketSeconds: 3600,
			UpSeconds: 1350, DownSeconds: 450, UnknownSeconds: 1800,
			MaxGapSeconds: 30, Observations: 120,
		},
		{
			ResourceKind: model.KindMonitor, ResourceID: "api",
			BucketStart: historyBase.Add(time.Hour), BucketSeconds: 3600,
			UpSeconds: 1350, DownSeconds: 450, UnknownSeconds: 1800,
			MaxGapSeconds: 45, Observations: 60,
		},
	})
	if err != nil {
		t.Fatalf("seed rollups: %v", err)
	}

	srv := historyServer(t, db, nil)
	status, body, header := get(t, srv,
		"/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+
			"from=2026-10-19T00:00:00Z&to=2026-10-19T02:00:00Z")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	if got := header.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}

	want := `{"resource":{"id":"api","kind":"monitor"},` +
		`"window":{"from":"2026-10-19T00:00:00Z","to":"2026-10-19T02:00:00Z"},` +
		`"resolution":"hourly","bucket_seconds":3600,"buckets":[` +
		`{"from":"2026-10-19T00:00:00Z","to":"2026-10-19T01:00:00Z",` +
		`"up_seconds":1350,"down_seconds":450,"unknown_seconds":1800,` +
		`"max_gap_seconds":30,"observations":120},` +
		`{"from":"2026-10-19T01:00:00Z","to":"2026-10-19T02:00:00Z",` +
		`"up_seconds":1350,"down_seconds":450,"unknown_seconds":1800,` +
		`"max_gap_seconds":45,"observations":60}` +
		`],"availability":0.75,"covered_seconds":3600,"coverage":0.5,` +
		`"max_observation_gap_seconds":45,"observations":180}` + "\n"
	if got := string(body); got != want {
		t.Errorf("document =\n%s\nwant\n%s", got, want)
	}
}

// TestHistoryHourlyGapAcrossBucketBoundary pins the resolution figure when the
// longest gap spans a bucket edge: two observations a second apart in one bucket
// and two more at the far end of the next hide a gap of 7197 seconds, which the
// per-bucket max_gap_seconds cannot see (finding 6, §8.3.1).
func TestHistoryHourlyGapAcrossBucketBoundary(t *testing.T) {
	db := openHistoryStore(t)
	ctx := context.Background()

	first := historyBase
	second := historyBase.Add(time.Second)
	nextFirst := historyBase.Add(2*time.Hour - 2*time.Second)
	nextLast := historyBase.Add(2*time.Hour - time.Second)

	err := db.WriteRollups(ctx, []store.Rollup{
		{
			ResourceKind: model.KindMonitor, ResourceID: "api",
			BucketStart: historyBase, BucketSeconds: 3600,
			UpSeconds: 3600, MaxGapSeconds: 1, Observations: 2,
			FirstObservationAt: first, LastObservationAt: second,
		},
		{
			ResourceKind: model.KindMonitor, ResourceID: "api",
			BucketStart: historyBase.Add(time.Hour), BucketSeconds: 3600,
			UpSeconds: 3600, MaxGapSeconds: 1, Observations: 2,
			FirstObservationAt: nextFirst, LastObservationAt: nextLast,
		},
	})
	if err != nil {
		t.Fatalf("seed rollups: %v", err)
	}

	srv := historyServer(t, db, nil)
	status, body, _ := get(t, srv,
		"/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+
			"from=2026-10-19T00:00:00Z&to=2026-10-19T02:00:00Z")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	var doc hourlyHistoryDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.MaxObservationGapSeconds != 7197 {
		t.Errorf("max_observation_gap_seconds = %d, want 7197 (crosses the bucket edge)",
			doc.MaxObservationGapSeconds)
	}
	// The per-bucket figures are unchanged: each bucket's own longest gap is one
	// second, and the edge gap belongs to neither bucket.
	for i, b := range doc.Buckets {
		if b.MaxGapSeconds != 1 {
			t.Errorf("bucket %d max_gap_seconds = %d, want 1", i, b.MaxGapSeconds)
		}
	}
}

func TestHistoryHourlySparseObservationGaps(t *testing.T) {
	edge := historyBase.Add(time.Hour)
	first := store.Rollup{
		BucketStart: historyBase, BucketSeconds: 3600, MaxGapSeconds: 3600, Observations: 1,
		FirstObservationAt: edge.Add(-time.Second), LastObservationAt: edge.Add(-time.Second),
	}
	for _, tc := range []struct {
		name    string
		second  store.Rollup
		wantGap int64
		wantObs int64
	}{
		{"adjacent observations", store.Rollup{Observations: 1, FirstObservationAt: edge, LastObservationAt: edge}, 1, 2},
		{"one observation in the window", store.Rollup{}, 7200, 1},
		{"legacy row without observation times", store.Rollup{Observations: 1}, 7200, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.second.BucketStart = edge
			tc.second.BucketSeconds, tc.second.MaxGapSeconds = 3600, 3600
			srv := historyServer(t, &fakeHistory{rollups: []store.Rollup{first, tc.second}}, nil)
			status, body, _ := get(t, srv, "/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+
				"from=2026-10-19T00:00:00Z&to=2026-10-19T02:00:00Z")
			if status != http.StatusOK {
				t.Fatalf("history returned %d: %s", status, body)
			}
			var doc hourlyHistoryDocument
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatalf("decode: %v; body=%s", err, body)
			}
			if doc.MaxObservationGapSeconds != tc.wantGap {
				t.Errorf("max_observation_gap_seconds = %d, want %d", doc.MaxObservationGapSeconds, tc.wantGap)
			}
			if doc.Observations != tc.wantObs {
				t.Errorf("observations = %d, want %d", doc.Observations, tc.wantObs)
			}
			if len(doc.Buckets) != 2 || doc.Buckets[0].MaxGapSeconds != 3600 || doc.Buckets[1].MaxGapSeconds != 3600 {
				t.Errorf("bucket gaps changed: %+v", doc.Buckets)
			}
		})
	}
}

func TestHistoryHourlyObservationGapEdgeCases(t *testing.T) {
	bucketAt := func(hour int, r store.Rollup) store.Rollup {
		r.BucketStart = historyBase.Add(time.Duration(hour) * time.Hour)
		r.BucketSeconds = 3600
		return r
	}
	multi := func(hour int) store.Rollup {
		start := historyBase.Add(time.Duration(hour) * time.Hour)
		return bucketAt(hour, store.Rollup{
			Observations: 2, MaxGapSeconds: 1,
			FirstObservationAt: start, LastObservationAt: start.Add(time.Second),
		})
	}
	multiLegacy := func(hour int) store.Rollup {
		return bucketAt(hour, store.Rollup{Observations: 2, MaxGapSeconds: 30})
	}
	single := func(hour int, at time.Duration) store.Rollup {
		ts := historyBase.Add(time.Duration(hour)*time.Hour + at)
		return bucketAt(hour, store.Rollup{
			Observations: 1, MaxGapSeconds: 3600,
			FirstObservationAt: ts, LastObservationAt: ts,
		})
	}
	singleLegacy := func(hour int) store.Rollup {
		return bucketAt(hour, store.Rollup{Observations: 1, MaxGapSeconds: 3600})
	}
	empty := func(hour int) store.Rollup {
		return bucketAt(hour, store.Rollup{MaxGapSeconds: 3600})
	}
	sameSecondPair := func(hour int) store.Rollup {
		start := historyBase.Add(time.Duration(hour) * time.Hour)
		return bucketAt(hour, store.Rollup{
			Observations: 2, MaxGapSeconds: 0,
			FirstObservationAt: start, LastObservationAt: start,
		})
	}

	for _, tc := range []struct {
		name     string
		rows     []store.Rollup
		want     int64
		wantObs  int64
		checkObs bool
	}{
		{name: "M+SL keeps fallback width", rows: []store.Rollup{multi(0), singleLegacy(1)}, want: 3600},
		{name: "SL+M keeps fallback width", rows: []store.Rollup{singleLegacy(0), multi(1)}, want: 3600},
		{name: "M+SL+M keeps fallback width", rows: []store.Rollup{multi(0), singleLegacy(1), multi(2)}, want: 3600},
		{name: "ML+S keeps fallback width", rows: []store.Rollup{multiLegacy(0), single(1, 10*time.Second)}, want: 3600},
		{name: "S+ML keeps fallback width", rows: []store.Rollup{single(0, 10*time.Second), multiLegacy(1)}, want: 3600},
		{name: "S+ML+S keeps fallback width", rows: []store.Rollup{single(0, 10*time.Second), multiLegacy(1), single(2, 10*time.Second)}, want: 3600},
		{name: "same-second pair alone", rows: []store.Rollup{sameSecondPair(0)}, want: 0},
		{name: "same-second pair with empty bucket", rows: []store.Rollup{sameSecondPair(0), empty(1)}, want: 0},
		{name: "S+E+S spans empty bucket", rows: []store.Rollup{single(0, 3599*time.Second), empty(1), single(2, 5*time.Second)}, want: 3606},
		{name: "large cross-bucket gap between singletons", rows: []store.Rollup{single(0, 0), single(1, 3599*time.Second)}, want: 7199},
		{name: "single bucket with one observation", rows: []store.Rollup{single(0, 10*time.Second)}, want: 3600},
		{name: "single empty bucket", rows: []store.Rollup{empty(0)}, want: 3600},
		{
			name: "negative observation row ignored",
			rows: []store.Rollup{
				single(0, 0),
				bucketAt(1, store.Rollup{
					Observations: -1, MaxGapSeconds: 99999,
					FirstObservationAt: historyBase.Add(90 * time.Minute),
					LastObservationAt:  historyBase.Add(90 * time.Minute),
				}),
				single(2, 3599*time.Second),
			},
			want:    10799,
			wantObs: 2,
		},
		{
			name: "inverted timestamps fall back to window width",
			rows: []store.Rollup{
				bucketAt(0, store.Rollup{
					Observations: 1, MaxGapSeconds: 3600,
					FirstObservationAt: historyBase.Add(time.Hour),
					LastObservationAt:  historyBase.Add(time.Hour),
				}),
				bucketAt(1, store.Rollup{
					Observations: 1, MaxGapSeconds: 3600,
					FirstObservationAt: historyBase.Add(time.Hour - time.Second),
					LastObservationAt:  historyBase.Add(time.Hour - time.Second),
				}),
			},
			want:    7200,
			wantObs: 2,
		},
		{
			name: "S0+M1_inv folds adjacent singleton",
			rows: []store.Rollup{
				single(0, 3599*time.Second),
				bucketAt(1, store.Rollup{
					Observations: 2, MaxGapSeconds: 10,
					FirstObservationAt: historyBase.Add(3598 * time.Second),
					LastObservationAt:  historyBase.Add(3599 * time.Second),
				}),
			},
			want:    3600,
			wantObs: 3,
		},
		{
			name: "M0+S1_inv folds inverted singleton",
			rows: []store.Rollup{
				multi(0),
				bucketAt(1, store.Rollup{
					Observations: 1, MaxGapSeconds: 3600,
					FirstObservationAt: historyBase,
					LastObservationAt:  historyBase,
				}),
			},
			want:    3600,
			wantObs: 3,
		},
		{
			name: "S0+S1_inv+S2 resets boundary with no measured pair",
			rows: []store.Rollup{
				single(0, 3599*time.Second),
				bucketAt(1, store.Rollup{
					Observations: 1, MaxGapSeconds: 3600,
					FirstObservationAt: historyBase.Add(3598 * time.Second),
					LastObservationAt:  historyBase.Add(3598 * time.Second),
				}),
				bucketAt(2, store.Rollup{
					Observations: 1, MaxGapSeconds: 3600,
					FirstObservationAt: historyBase.Add(time.Hour),
					LastObservationAt:  historyBase.Add(time.Hour),
				}),
			},
			want:    10800,
			wantObs: 3,
		},
		{
			name: "S0+S1+S2_inv folds singleton adjacent to inversion",
			rows: []store.Rollup{
				single(0, 3599*time.Second),
				single(1, 0),
				bucketAt(2, store.Rollup{
					Observations: 1, MaxGapSeconds: 3600,
					FirstObservationAt: historyBase.Add(3599 * time.Second),
					LastObservationAt:  historyBase.Add(3599 * time.Second),
				}),
			},
			want:    3600,
			wantObs: 3,
		},
		{
			name: "S0+S1_inv+M2 does not measure across inverted row",
			rows: []store.Rollup{
				single(0, 50*time.Minute),
				bucketAt(1, store.Rollup{
					Observations: 1, MaxGapSeconds: 3600,
					FirstObservationAt: historyBase.Add(10 * time.Minute),
					LastObservationAt:  historyBase.Add(10 * time.Minute),
				}),
				multi(2),
			},
			want:    3600,
			wantObs: 4,
		},
		{
			name: "intra-bucket inversion folds singleton and resets boundary",
			rows: []store.Rollup{
				single(0, 50*time.Minute),
				bucketAt(1, store.Rollup{
					Observations: 2, MaxGapSeconds: 10,
					FirstObservationAt: historyBase.Add(90 * time.Minute),
					LastObservationAt:  historyBase.Add(80 * time.Minute),
				}),
				bucketAt(2, store.Rollup{
					Observations: 2, MaxGapSeconds: 1,
					FirstObservationAt: historyBase.Add(150 * time.Minute),
					LastObservationAt:  historyBase.Add(150*time.Minute + time.Second),
				}),
			},
			want:    3600,
			wantObs: 5,
		},
		{
			name: "corrupt obs=1 with zero max gap in break",
			rows: []store.Rollup{
				multi(0),
				bucketAt(1, store.Rollup{Observations: 1, MaxGapSeconds: 0}),
			},
			want:    3600,
			wantObs: 3,
		},
		{
			name: "corrupt obs=1 with zero max gap before break",
			rows: []store.Rollup{
				bucketAt(0, store.Rollup{
					Observations: 1, MaxGapSeconds: 0,
					FirstObservationAt: historyBase.Add(59 * time.Minute),
					LastObservationAt:  historyBase.Add(59 * time.Minute),
				}),
				multiLegacy(1),
			},
			want:    3600,
			wantObs: 3,
		},
		{
			name: "corrupt obs=1 with zero max gap after break",
			rows: []store.Rollup{
				multiLegacy(0),
				bucketAt(1, store.Rollup{
					Observations: 1, MaxGapSeconds: 0,
					FirstObservationAt: historyBase.Add(70 * time.Minute),
					LastObservationAt:  historyBase.Add(70 * time.Minute),
				}),
			},
			want:    3600,
			wantObs: 3,
		},
		{
			name: "missing first edge only breaks adjacency",
			rows: []store.Rollup{
				single(0, 50*time.Minute),
				bucketAt(1, store.Rollup{
					Observations: 2, MaxGapSeconds: 10,
					LastObservationAt: historyBase.Add(90 * time.Minute),
				}),
				multi(2),
			},
			want:    3600,
			wantObs: 5,
		},
		{
			name: "missing last edge only breaks adjacency",
			rows: []store.Rollup{
				single(0, 50*time.Minute),
				bucketAt(1, store.Rollup{
					Observations: 2, MaxGapSeconds: 10,
					FirstObservationAt: historyBase.Add(70 * time.Minute),
				}),
				multi(2),
			},
			want:    3600,
			wantObs: 5,
		},
		{
			name: "S0+M1_inv(intra)+S2 resets boundary and folds singletons",
			rows: []store.Rollup{
				single(0, 50*time.Minute),
				bucketAt(1, store.Rollup{
					Observations: 2, MaxGapSeconds: 10,
					FirstObservationAt: historyBase.Add(90 * time.Minute),
					LastObservationAt:  historyBase.Add(80 * time.Minute),
				}),
				single(2, 10*time.Minute),
			},
			want:    3600,
			wantObs: 4,
		},
		{
			name: "S0+E+S1_inv+S2 resets boundary across empty bucket",
			rows: []store.Rollup{
				single(0, 50*time.Minute),
				empty(1),
				bucketAt(2, store.Rollup{
					Observations: 1, MaxGapSeconds: 3600,
					FirstObservationAt: historyBase.Add(40 * time.Minute),
					LastObservationAt:  historyBase.Add(40 * time.Minute),
				}),
				single(3, 10*time.Minute),
			},
			want:    14400,
			wantObs: 3,
		},
		{
			name: "SL0+E+S1 falls back to window width",
			rows: []store.Rollup{
				singleLegacy(0),
				empty(1),
				single(2, 10*time.Minute),
			},
			want:    10800,
			wantObs: 2,
		},
		{
			name: "M0+S1_inv+S2 resets boundary and keeps fallback",
			rows: []store.Rollup{
				multi(0),
				bucketAt(1, store.Rollup{
					Observations: 1, MaxGapSeconds: 3600,
					FirstObservationAt: historyBase,
					LastObservationAt:  historyBase,
				}),
				single(2, 10*time.Minute),
			},
			want:    3600,
			wantObs: 4,
		},
		{
			name: "negative-only row excluded from summary count",
			rows: []store.Rollup{
				bucketAt(0, store.Rollup{
					Observations: -1, MaxGapSeconds: 99999,
					FirstObservationAt: historyBase,
					LastObservationAt:  historyBase,
				}),
			},
			want:     3600,
			wantObs:  0,
			checkObs: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			to := historyBase.Add(time.Duration(len(tc.rows)) * time.Hour).Format(time.RFC3339)
			srv := historyServer(t, &fakeHistory{rollups: tc.rows}, nil)
			status, body, _ := get(t, srv,
				"/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+
					"from=2026-10-19T00:00:00Z&to="+to)
			if status != http.StatusOK {
				t.Fatalf("history returned %d: %s", status, body)
			}
			var doc hourlyHistoryDocument
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatalf("decode: %v; body=%s", err, body)
			}
			if doc.MaxObservationGapSeconds != tc.want {
				t.Errorf("max_observation_gap_seconds = %d, want %d", doc.MaxObservationGapSeconds, tc.want)
			}
			if (tc.checkObs || tc.wantObs > 0) && doc.Observations != tc.wantObs {
				t.Errorf("observations = %d, want %d", doc.Observations, tc.wantObs)
			}
		})
	}
}

// TestHistoryHourlyGapAdjacency pins which buckets a cross-bucket gap may span.
// An empty bucket between two boundary-bearing buckets does not interrupt the
// gap: the observations on either side are still consecutive. A bucket that has
// observations but no edge times does interrupt it: the pair is not consecutive,
// and no gap is invented across the missing evidence (finding 6).
func TestHistoryHourlyGapAdjacency(t *testing.T) {
	from := historyBase
	thirdStart := historyBase.Add(2 * time.Hour)
	thirdFirst := thirdStart.Add(5 * time.Second)
	thirdLast := thirdStart.Add(6 * time.Second)

	cases := []struct {
		name   string
		middle store.Rollup
		want   int64
	}{
		{
			name: "empty bucket between",
			middle: store.Rollup{
				ResourceKind: model.KindMonitor, ResourceID: "api",
				BucketStart: historyBase.Add(time.Hour), BucketSeconds: 3600,
				UnknownSeconds: 3600, MaxGapSeconds: 3600,
			},
			want: 7204, // 2h+5s - 1s, spanning the empty hour
		},
		{
			name: "observed bucket without boundary times breaks adjacency",
			middle: store.Rollup{
				ResourceKind: model.KindMonitor, ResourceID: "api",
				BucketStart: historyBase.Add(time.Hour), BucketSeconds: 3600,
				UpSeconds: 3600, MaxGapSeconds: 3600, Observations: 5,
			},
			want: 3600, // only the bucket-local gaps are claimed
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openHistoryStore(t)
			ctx := context.Background()
			err := db.WriteRollups(ctx, []store.Rollup{
				{
					ResourceKind: model.KindMonitor, ResourceID: "api",
					BucketStart: from, BucketSeconds: 3600,
					UpSeconds: 3600, MaxGapSeconds: 1, Observations: 2,
					FirstObservationAt: from, LastObservationAt: from.Add(time.Second),
				},
				tc.middle,
				{
					ResourceKind: model.KindMonitor, ResourceID: "api",
					BucketStart: thirdStart, BucketSeconds: 3600,
					UpSeconds: 3600, MaxGapSeconds: 1, Observations: 2,
					FirstObservationAt: thirdFirst, LastObservationAt: thirdLast,
				},
			})
			if err != nil {
				t.Fatalf("seed rollups: %v", err)
			}

			srv := historyServer(t, db, nil)
			status, body, _ := get(t, srv,
				"/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+
					"from=2026-10-19T00:00:00Z&to=2026-10-19T03:00:00Z")
			if status != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%q", status, body)
			}
			var doc hourlyHistoryDocument
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if doc.MaxObservationGapSeconds != tc.want {
				t.Errorf("max_observation_gap_seconds = %d, want %d",
					doc.MaxObservationGapSeconds, tc.want)
			}
		})
	}
}

// TestHistoryHourlyEmptyWarmTier: a resource with no rollups is a 200 with an
// empty bucket list and null availability, never a 404. "Nothing warm was ever
// written for this resource" is not "this resource does not exist" (§8.3).
//
// With no rows there is no stored grid to infer a bucket width from, so
// bucket_seconds is 0 and the window is vacuously aligned: the aligned-window
// check only applies to a warm tier that has buckets to sum.
func TestHistoryHourlyEmptyWarmTier(t *testing.T) {
	srv := historyServer(t, openHistoryStore(t), nil)

	status, body, _ := get(t, srv,
		"/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+hourlyWindowQuery)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}

	want := `{"resource":{"id":"api","kind":"monitor"},` +
		`"window":{"from":"2026-10-19T00:00:00Z","to":"2026-10-19T01:00:00Z"},` +
		`"resolution":"hourly","bucket_seconds":0,"buckets":[],` +
		`"availability":null,"covered_seconds":0,"coverage":0,` +
		`"max_observation_gap_seconds":0,"observations":0}` + "\n"
	if got := string(body); got != want {
		t.Errorf("document =\n%s\nwant\n%s", got, want)
	}
}

// TestHistoryHourlyRejectsMoreThanMaxBuckets: the read asks for one bucket past
// the cap, and the sentinel row makes the handler answer the bounded 422 rather
// than publish a summary over a truncated warm window (§8.4, D-RUP).
func TestHistoryHourlyRejectsMoreThanMaxBuckets(t *testing.T) {
	db := openHistoryStore(t)
	ctx := context.Background()

	const buckets = maxHistoryBuckets + 1 // 2001h ≈ 83.4 days, inside the 90-day cap
	rows := make([]store.Rollup, buckets)
	for i := range rows {
		rows[i] = store.Rollup{
			ResourceKind: model.KindMonitor, ResourceID: "api",
			BucketStart: historyBase.Add(time.Duration(i) * time.Hour), BucketSeconds: 3600,
			UpSeconds: 3600, Observations: 120,
		}
	}
	if err := db.WriteRollups(ctx, rows); err != nil {
		t.Fatalf("seed rollups: %v", err)
	}

	srv := historyServer(t, db, nil)
	from := historyBase.Format(time.RFC3339)
	to := historyBase.Add(buckets * time.Hour).Format(time.RFC3339)
	status, body, _ := get(t, srv,
		"/api/v1/history?kind=monitor&resource=api&resolution=hourly&from="+from+"&to="+to)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body=%q", status, body)
	}

	want := `{"error":{"type":"window_too_large","message":"window contains more ` +
		fmt.Sprintf("rollup buckets than can be summarised (limit %d); narrow the window", maxHistoryBuckets) +
		`"}}` + "\n"
	if got := string(body); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// TestHistoryHourlyVisibility: the warm-tier branch sits behind the same scope
// and existence checks as the auto branch. An invisible resource is 404 in both
// modes and no rollup, transition or observation read happens (§11.4).
func TestHistoryHourlyVisibility(t *testing.T) {
	access := staticAccess{scope: authz.Scope{Resources: map[authz.ResourceRef]bool{
		{Kind: model.KindMonitor, ID: "api"}: true,
	}}}
	for _, tc := range []struct{ name, query string }{
		{"default", ""},
		{"auto", "resolution=auto&"},
		{"hourly", "resolution=hourly&"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &fakeHistory{rollups: []store.Rollup{{
				ResourceKind: model.KindGroup, ResourceID: "edge",
				BucketStart: historyBase, BucketSeconds: 3600, UpSeconds: 3600,
			}}}
			srv := New(Deps{
				Provider: &fakeProvider{snap: engine.Snapshot{
					GeneratedAt: historyBase,
					Monitors:    []engine.MonitorView{{ID: "api", Name: "api", State: model.StateUp, Enabled: true}},
					Groups:      []engine.GroupView{{ID: "edge", Name: "edge", State: model.StateUp, Policy: model.PolicyAll}},
				}},
				Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: access,
				History: h, Log: discardLogger(),
			})
			srv.now = func() time.Time { return historyBase.Add(time.Hour) }

			status, body, _ := get(t, srv, "/api/v1/history?kind=group&resource=edge&"+tc.query+historyWindowQuery)
			if status != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body=%q", status, body)
			}
			if got, want := string(body), "unknown resource\n"; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
			if transitions, lastBefore := h.calls(); transitions != 0 || lastBefore != 0 {
				t.Errorf("history reads = (%d, %d) for an invisible resource", transitions, lastBefore)
			}
			if calls, _ := h.rollupReads(); calls != 0 {
				t.Errorf("Rollups calls = %d for an invisible resource, want 0", calls)
			}
		})
	}
}

// TestHistoryHourlyRejectsBadResolution covers the bounded 400s: an unknown
// resolution value and include=results on a warm-tier query. Both are answered
// before any store read.
func TestHistoryHourlyRejectsBadResolution(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{
			"unknown resolution",
			"kind=monitor&resource=api&resolution=weekly&" + historyWindowQuery,
			"invalid resolution: want auto or hourly\n",
		},
		{
			"results need auto",
			"kind=monitor&resource=api&resolution=hourly&include=results&" + historyWindowQuery,
			"include=results requires resolution=auto\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &fakeHistory{}
			srv := historyServer(t, h, nil)

			status, body, _ := get(t, srv, "/api/v1/history?"+tc.query)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%q", status, body)
			}
			if got := string(body); got != tc.want {
				t.Errorf("body = %q, want %q", got, tc.want)
			}
			if transitions, lastBefore := h.calls(); transitions != 0 || lastBefore != 0 {
				t.Errorf("history reads = (%d, %d) for a rejected request", transitions, lastBefore)
			}
			if calls, _ := h.rollupReads(); calls != 0 {
				t.Errorf("Rollups calls = %d for a rejected request, want 0", calls)
			}
		})
	}
}

// TestHistoryHourlyBoundsTheRead pins the warm-tier read cap: the store is
// asked for one row beyond maxHistoryBuckets so a full page can be recognised
// as truncated.
func TestHistoryHourlyBoundsTheRead(t *testing.T) {
	h := &fakeHistory{rollups: []store.Rollup{{
		ResourceKind: model.KindMonitor, ResourceID: "api",
		BucketStart: historyBase, BucketSeconds: 3600, UpSeconds: 3600,
	}}}
	srv := historyServer(t, h, nil)

	_, body, _ := get(t, srv,
		"/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+hourlyWindowQuery)
	if calls, limit := h.rollupReads(); calls != 1 || limit != maxHistoryBuckets+1 {
		t.Errorf("Rollups calls, limit = (%d, %d), want (1, %d)", calls, limit, maxHistoryBuckets+1)
	}
	var doc struct {
		Resolution string            `json:"resolution"`
		Buckets    []json.RawMessage `json:"buckets"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.Resolution != resolutionHourly {
		t.Errorf("resolution = %q, want %q", doc.Resolution, resolutionHourly)
	}
	if len(doc.Buckets) != 1 {
		t.Errorf("buckets = %d, want 1", len(doc.Buckets))
	}
}

// hourlyUnalignedBody is the bounded 400 a window that does not tile the stored
// rollup grid gets. It is a fixed string: nothing about the caller's window or
// the stored grid is echoed (§10.1).
const hourlyUnalignedBody = "window must align to the rollup bucket (e.g. resolution=hourly requires whole buckets)\n"

// TestHistoryHourlyRejectsUnalignedWindow: buckets are summed whole, so a
// window whose edges fall inside a bucket would drop the bucket overlapping
// `from` or count time beyond `to`. The handler refuses it rather than shifting
// the window, which would answer a different question than the caller asked.
func TestHistoryHourlyRejectsUnalignedWindow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
	}{
		{
			// 00:30–01:30 is one hour long, but neither edge sits on the 1h
			// grid: the bucket at 01:00 would be counted whole and the window
			// would be shifted by 30 minutes.
			"edges cut into buckets",
			"from=2026-10-19T00:30:00Z&to=2026-10-19T01:30:00Z",
		},
		{
			// 90 minutes is not a whole number of one-hour buckets.
			"duration is not a whole bucket",
			"from=2026-10-19T00:00:00Z&to=2026-10-19T01:30:00Z",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &fakeHistory{rollups: []store.Rollup{{
				ResourceKind: model.KindMonitor, ResourceID: "api",
				BucketStart: historyBase.Add(time.Hour), BucketSeconds: 3600, UpSeconds: 3600,
			}}}
			srv := historyServer(t, h, nil)

			status, body, _ := get(t, srv,
				"/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+tc.query)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%q", status, body)
			}
			if got := string(body); got != hourlyUnalignedBody {
				t.Errorf("body = %q, want %q", got, hourlyUnalignedBody)
			}
		})
	}
}

// TestHistoryHourlyAlignedWindowExactMath pins the arithmetic on a window that
// tiles the grid: covered seconds are the two whole buckets, availability is
// up/(up+down), and coverage is exactly 1.0 against the requested window — no
// rounding from an unaligned edge, no bucket outside the window.
func TestHistoryHourlyAlignedWindowExactMath(t *testing.T) {
	h := &fakeHistory{rollups: []store.Rollup{
		{
			ResourceKind: model.KindMonitor, ResourceID: "api",
			BucketStart: historyBase, BucketSeconds: 3600,
			UpSeconds: 2700, DownSeconds: 900, MaxGapSeconds: 10, Observations: 100,
		},
		{
			ResourceKind: model.KindMonitor, ResourceID: "api",
			BucketStart: historyBase.Add(time.Hour), BucketSeconds: 3600,
			UpSeconds: 900, DownSeconds: 2700, MaxGapSeconds: 20, Observations: 50,
		},
	}}
	srv := historyServer(t, h, nil)

	status, body, _ := get(t, srv,
		"/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+
			"from=2026-10-19T00:00:00Z&to=2026-10-19T02:00:00Z")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}

	var doc hourlyHistoryDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.BucketSeconds != 3600 {
		t.Errorf("bucket_seconds = %d, want 3600", doc.BucketSeconds)
	}
	if len(doc.Buckets) != 2 {
		t.Fatalf("buckets = %d, want 2", len(doc.Buckets))
	}
	if got, want := doc.Buckets[0].From, "2026-10-19T00:00:00Z"; got != want {
		t.Errorf("first bucket from = %q, want %q", got, want)
	}
	if got, want := doc.Buckets[1].To, "2026-10-19T02:00:00Z"; got != want {
		t.Errorf("last bucket to = %q, want %q", got, want)
	}
	if doc.CoveredSeconds != 7200 {
		t.Errorf("covered_seconds = %d, want 7200", doc.CoveredSeconds)
	}
	if doc.Availability == nil || *doc.Availability != 0.5 {
		t.Errorf("availability = %v, want 0.5", doc.Availability)
	}
	if doc.Coverage != 1 {
		t.Errorf("coverage = %v, want 1", doc.Coverage)
	}
	if doc.MaxObservationGapSeconds != 20 {
		t.Errorf("max_observation_gap_seconds = %d, want 20", doc.MaxObservationGapSeconds)
	}
	if doc.Observations != 150 {
		t.Errorf("observations = %d, want 150", doc.Observations)
	}
}

// TestHistoryHourlyRejectsCorruptGrid: the warm tier is written on one grid, so
// rows of another width or off that grid mean the stored data cannot be summed
// honestly over the window. That is a 400, not a partial or double-counted
// summary.
func TestHistoryHourlyRejectsCorruptGrid(t *testing.T) {
	for _, tc := range []struct {
		name   string
		query  string
		rollup []store.Rollup
	}{
		{
			// 01:00 sits on the grid, but its bucket is half an hour wide:
			// publishing it whole would claim time beyond the bucket.
			"mixed bucket widths",
			"from=2026-10-19T00:00:00Z&to=2026-10-19T02:00:00Z",
			[]store.Rollup{
				{ResourceKind: model.KindMonitor, ResourceID: "api", BucketStart: historyBase, BucketSeconds: 3600},
				{ResourceKind: model.KindMonitor, ResourceID: "api", BucketStart: historyBase.Add(time.Hour), BucketSeconds: 1800},
			},
		},
		{
			// 01:30 is not `from + k*1h`.
			"off-grid bucket start",
			"from=2026-10-19T00:00:00Z&to=2026-10-19T03:00:00Z",
			[]store.Rollup{
				{ResourceKind: model.KindMonitor, ResourceID: "api", BucketStart: historyBase, BucketSeconds: 3600},
				{ResourceKind: model.KindMonitor, ResourceID: "api", BucketStart: historyBase.Add(90 * time.Minute), BucketSeconds: 3600},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := historyServer(t, &fakeHistory{rollups: tc.rollup}, nil)

			status, body, _ := get(t, srv,
				"/api/v1/history?kind=monitor&resource=api&resolution=hourly&"+tc.query)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%q", status, body)
			}
			if got := string(body); got != hourlyUnalignedBody {
				t.Errorf("body = %q, want %q", got, hourlyUnalignedBody)
			}
		})
	}
}
