package engine

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/history"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

func TestRestartHistoryExpiresAtObservationDeadline(t *testing.T) {
	// Declare the later deadline first. The group must become UNKNOWN
	// when web expires, then DOWN only when the heartbeat is overdue.
	const cfg = `
risu:
  name: engine-test
defaults:
  interval: 30s
  timeout: 1s
monitors:
  - id: beat
    type: push
    max_age: 5m
    push:
      token: ` + pushToken + `
  - id: web
    type: http
    url: https://example.org/
    max_age: 2m
groups:
  - id: edge
    policy: all
    members: [web, beat]
`
	simultaneous := strings.Replace(cfg, "5m", "2m", 1)
	for _, tc := range []struct {
		name              string
		first, restart    string
		wantWeb, wantBeat time.Duration
	}{
		{"unchanged", cfg, cfg, 2 * time.Minute, 5 * time.Minute},
		{"simultaneous", simultaneous, simultaneous, 2 * time.Minute, 2 * time.Minute},
		{"policy changed while stopped", cfg, strings.Replace(cfg, "2m", "1m", 1), time.Hour, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clk := clock.NewFake(base)
			db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			start := func(config string) *Engine {
				t.Helper()
				e, err := New(writeConfig(t, config), db, bus.New(), clk, testLogger())
				if err != nil {
					t.Fatal(err)
				}
				return e
			}
			e := start(tc.first)
			for _, id := range []string{"web", "beat"} {
				m := e.monitors[id]
				if ok, err := e.applyOutcome(ctx, m, m.cfg, base, check.Outcome{OK: true, Class: model.ResultOK}); err != nil || !ok {
					t.Fatalf("seed %s: %v, %v", id, ok, err)
				}
			}
			before := len(transitionsOf(t, db, model.KindGroup, "edge"))
			clk.Advance(time.Hour)
			start(tc.restart)
			webAt, beatAt := store.FormatTime(base.Add(tc.wantWeb)), store.FormatTime(base.Add(tc.wantBeat))
			for id, at := range map[string]string{"web": webAt, "beat": beatAt} {
				rows := transitionsOf(t, db, model.KindMonitor, id)
				if len(rows) != 2 || rows[1].at != at {
					t.Fatalf("%s transitions = %+v, want expiry at %s", id, rows, at)
				}
			}
			group := transitionsOf(t, db, model.KindGroup, "edge")[before:]
			if tc.wantWeb < tc.wantBeat {
				if len(group) != 2 || group[0].at != webAt || group[0].to != string(model.StateUnknown) {
					t.Fatalf("want UNKNOWN at %s before DOWN, got %+v", webAt, group)
				}
				group = group[1:]
			}
			if len(group) != 1 || group[0].at != beatAt || group[0].to != string(model.StateDown) {
				t.Fatalf("want DOWN at %s, got %+v", beatAt, group)
			}
			if tc.first != tc.restart {
				return
			}

			from, to := base.Add(10*time.Minute), base.Add(50*time.Minute)
			prev, err := db.LastTransitionBefore(ctx, model.KindMonitor, "web", from)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := db.TransitionsBetween(ctx, model.KindMonitor, "web", from, to, 100)
			if err != nil {
				t.Fatal(err)
			}
			summary := history.FromTransitions(prev, rows, nil, history.Window{From: from, To: to})
			if summary.Coverage != 0 || summary.Availability != nil || summary.CoveredSeconds != 0 {
				t.Errorf("offline window counted as observed: %+v", summary)
			}
		})
	}
}
