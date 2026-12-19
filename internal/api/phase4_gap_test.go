package api

// Independent Phase 4 API gap-filling verification (§10.2, §11.3). Additive
// only. The resolved filter is exercised end-to-end through the real handler
// and the real SQLite store, with more open incidents than the page size.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// pvGapIncidentStore opens a real store in a temp dir for the API route.
func pvGapIncidentStore(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "risu.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// 1. GET /api/v1/incidents?state=resolved applies the state filter in SQL
// BEFORE LIMIT: 7 resolved rows (older) are returned even though 60 open rows
// are newer and a naive page-then-filter would see zero resolved rows.
func TestPVGapResolvedFilterBeforeLimitAPI(t *testing.T) {
	db := pvGapIncidentStore(t)
	ctx := context.Background()
	base := pvAPIBase.Add(-24 * time.Hour)

	const resolvedCount, openCount = 7, 60
	for i := 0; i < resolvedCount; i++ {
		rid := fmt.Sprintf("resolved-%02d", i)
		if _, err := db.OpenIncident(ctx, store.Incident{
			ResourceKind: model.KindMonitor,
			ResourceID:   rid,
			OpenedAt:     base.Add(time.Duration(i) * time.Second),
			ResultClass:  model.ResultUnreachable,
		}, nil); err != nil {
			t.Fatalf("open resolved fixture %d: %v", i, err)
		}
		if _, err := db.ResolveIncident(ctx, model.KindMonitor, rid,
			base.Add(2*time.Hour), nil); err != nil {
			t.Fatalf("resolve fixture %d: %v", i, err)
		}
	}
	for i := 0; i < openCount; i++ {
		if _, err := db.OpenIncident(ctx, store.Incident{
			ResourceKind: model.KindMonitor,
			ResourceID:   fmt.Sprintf("open-%02d", i),
			// Newer than every resolved row: a post-LIMIT filter would fail.
			OpenedAt:    base.Add(time.Hour + time.Duration(i)*time.Second),
			ResultClass: model.ResultUnreachable,
		}, nil); err != nil {
			t.Fatalf("open fixture %d: %v", i, err)
		}
	}

	srv := pvServer(t, db, nil, pvGrants{authz.PermIncidentRead: true})
	status, body := pvDo(t, srv, http.MethodGet, "/api/v1/incidents?state=resolved&limit=5", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}

	var doc struct {
		Incidents []struct {
			ID         int64   `json:"id"`
			Open       bool    `json:"open"`
			ResolvedAt *string `json:"resolved_at"`
		} `json:"incidents"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode listing: %v; body=%q", err, body)
	}
	if len(doc.Incidents) != 5 {
		t.Fatalf("resolved incidents = %d, want the page size 5", len(doc.Incidents))
	}
	for i, in := range doc.Incidents {
		if in.Open || in.ResolvedAt == nil {
			t.Errorf("incident %d (id %d) is not resolved: open=%v resolved_at=%v",
				i, in.ID, in.Open, in.ResolvedAt)
		}
	}
}

func countSilences(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(t.Context(), `SELECT count(*) FROM silences`).Scan(&n); err != nil {
		t.Fatalf("count silences: %v", err)
	}
	return n
}

func TestSilenceDeadlinesPreserveRequestedTime(t *testing.T) {
	db := pvGapIncidentStore(t)
	srv := pvServer(t, db, db, pvGrants{authz.PermAlertSilence: true})
	srv.now = func() time.Time { return pvAPIBase.Add(800 * time.Millisecond) }

	for _, tc := range []struct {
		field   string
		want    time.Time // zero means expect 400
		wantErr string
	}{
		{`"duration":"500ms"`, pvAPIBase.Add(2 * time.Second), ""},
		{`"duration":"1s"`, pvAPIBase.Add(2 * time.Second), ""},
		{`"duration":"200ms"`, pvAPIBase.Add(time.Second), ""},
		{`"until":"2026-10-19T12:00:00.9Z"`, pvAPIBase.Add(time.Second), ""},
		{`"until":"2026-10-19T14:00:00.9+02:00"`, pvAPIBase.Add(time.Second), ""},
		{`"until":"2026-10-19T12:00:00.800000001Z"`, pvAPIBase.Add(time.Second), ""},
		{`"until":"2026-10-19T12:00:00.8000000001Z"`, pvAPIBase.Add(time.Second), ""},
		{`"until":"2026-10-19T12:00:00.8000000000Z"`, time.Time{}, "invalid duration"},
		{`"until":"2026-10-19T14:00:01.00000000001+02:00"`, pvAPIBase.Add(2 * time.Second), ""},
		{`"until":"9999-12-31T23:59:59.0000000001Z"`, time.Time{}, "exceeds 9999-12-31T23:59:59Z"},
		{`"until":"9999-12-31T23:59:59.0000000000Z"`, time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC), ""},
		{`"until":"2026-10-19T12:00:01Z"`, pvAPIBase.Add(time.Second), ""},
		{`"until":"9999-12-31T23:59:59.1+01:00"`, time.Date(9999, 12, 31, 23, 0, 0, 0, time.UTC), ""},
		{`"until":"2026-10-19T12:00:00.7Z"`, time.Time{}, "invalid duration"},
		{`"until":"2026-10-19T12:00:00.8Z"`, time.Time{}, "invalid duration"},
		{`"until":"9999-12-31T23:59:59.1Z"`, time.Time{}, "exceeds 9999-12-31T23:59:59Z"},
		{`"until":"9999-12-31T23:59:59-01:00"`, time.Time{}, "exceeds 9999-12-31T23:59:59Z"},
		{`"until":"9999-12-31T23:59:59.1-01:00"`, time.Time{}, "exceeds 9999-12-31T23:59:59Z"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			before := countSilences(t, db)
			payload := `{"resource":"api","kind":"monitor",` + tc.field + `}`
			status, body := pvDo(t, srv, http.MethodPost, "/api/v1/alerts/silence", payload)
			if tc.want.IsZero() {
				if status != http.StatusBadRequest {
					t.Fatalf("invalid deadline returned %d, want 400; body=%q", status, body)
				}
				if !strings.Contains(string(body), tc.wantErr) {
					t.Errorf("body = %q, want substring %q", body, tc.wantErr)
				}
				if after := countSilences(t, db); after != before {
					t.Errorf("silences rows = %d after rejected create, want %d", after, before)
				}
				return
			}
			var doc silenceDocument
			if status != http.StatusCreated || json.Unmarshal(body, &doc) != nil || !doc.Active {
				t.Fatalf("create returned %d %s, want active silence", status, body)
			}
			row, err := db.SilenceByID(t.Context(), doc.ID)
			if err != nil || row == nil ||
				!row.CreatedAt.Equal(pvAPIBase) || doc.CreatedAt != store.FormatTime(pvAPIBase) ||
				!row.Until.Equal(tc.want) || doc.Until != store.FormatTime(tc.want) {
				t.Fatalf("returned (%s, %s), stored (%v, %v), want created_at %v and deadline %v",
					doc.CreatedAt, doc.Until, row, err, pvAPIBase, tc.want)
			}
		})
	}
}

func TestSilenceDurationRoundingAndYearBound(t *testing.T) {
	db := pvGapIncidentStore(t)
	srv := pvServer(t, db, db, pvGrants{authz.PermAlertSilence: true})

	for _, tc := range []struct {
		name     string
		now      time.Time
		duration string
		want     time.Time // zero means expect 400
		wantErr  string
	}{
		{
			name:     "whole-second now 1s",
			now:      pvAPIBase,
			duration: "1s",
			want:     pvAPIBase.Add(time.Second),
		},
		{
			name:     "whole-second now 1ns",
			now:      pvAPIBase,
			duration: "1ns",
			want:     pvAPIBase.Add(time.Second),
		},
		{
			name:     "90d at sub-second now",
			now:      pvAPIBase.Add(800 * time.Millisecond),
			duration: "2160h",
			want:     pvAPIBase.Add(2160*time.Hour + time.Second),
		},
		{
			name:     "1s past year 9999",
			now:      time.Date(9999, 12, 31, 23, 59, 59, 500_000_000, time.UTC),
			duration: "1s",
			wantErr:  "exceeds 9999-12-31T23:59:59Z",
		},
		{
			name:     "90d past year 9999",
			now:      time.Date(9999, 12, 1, 0, 0, 0, 0, time.UTC),
			duration: "2160h",
			wantErr:  "exceeds 9999-12-31T23:59:59Z",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := countSilences(t, db)
			srv.now = func() time.Time { return tc.now }
			payload := `{"resource":"api","kind":"monitor","duration":"` + tc.duration + `"}`
			status, body := pvDo(t, srv, http.MethodPost, "/api/v1/alerts/silence", payload)
			if tc.want.IsZero() {
				if status != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400; body=%q", status, body)
				}
				if !strings.Contains(string(body), tc.wantErr) {
					t.Errorf("body = %q, want substring %q", body, tc.wantErr)
				}
				if after := countSilences(t, db); after != before {
					t.Errorf("silences rows = %d after rejected create, want %d", after, before)
				}
				return
			}
			var doc silenceDocument
			if status != http.StatusCreated || json.Unmarshal(body, &doc) != nil || !doc.Active {
				t.Fatalf("create returned %d %s, want active silence", status, body)
			}
			wantCreated := tc.now.UTC().Truncate(time.Second)
			row, err := db.SilenceByID(t.Context(), doc.ID)
			if err != nil || row == nil ||
				!row.CreatedAt.Equal(wantCreated) || doc.CreatedAt != store.FormatTime(wantCreated) ||
				!row.Until.Equal(tc.want) || doc.Until != store.FormatTime(tc.want) {
				t.Fatalf("returned (%s, %s), stored (%v, %v), want created_at %v and deadline %v",
					doc.CreatedAt, doc.Until, row, err, wantCreated, tc.want)
			}
		})
	}
}

// 2. The 90-day silence duration boundary is inclusive at exactly 90d and
// rejected one millisecond over.
func TestPVGapSilenceDurationBoundaryAPI(t *testing.T) {
	db := pvGapIncidentStore(t)
	srv := pvServer(t, db, db, pvGrants{authz.PermAlertSilence: true})

	cases := []struct {
		name   string
		body   string
		status int
	}{
		{"exactly 90d", `{"resource":"api","kind":"monitor","duration":"2160h"}`, http.StatusCreated},
		{"90d plus 1ms", `{"resource":"api","kind":"monitor","duration":"2160h0.001s"}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, body := pvDo(t, srv, http.MethodPost, "/api/v1/alerts/silence", c.body)
			if status != c.status {
				t.Fatalf("status = %d, want %d; body=%q", status, c.status, body)
			}
		})
	}
}
