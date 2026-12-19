package rollup

import (
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/history"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

var base = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)

func at(d time.Duration) time.Time { return base.Add(d) }

// tr builds one transition at base+d from -> to. IDs are irrelevant to the
// arithmetic but kept ascending so the slice is a valid log.
var nextID int64

func tr(d time.Duration, from, to model.State) model.Transition {
	nextID++
	return model.Transition{
		ID:           nextID,
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		FromState:    from,
		ToState:      to,
		At:           at(d),
		Cause:        model.CauseCheck,
	}
}

func obs(ds ...time.Duration) []time.Time {
	out := make([]time.Time, len(ds))
	for i, d := range ds {
		out[i] = at(d)
	}
	return out
}

func checkBuckets(t *testing.T, got []Bucket, want []Bucket) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d buckets, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if !got[i].Start.Equal(want[i].Start) {
			t.Errorf("bucket %d Start = %s, want %s", i, got[i].Start, want[i].Start)
		}
		got[i].Start = want[i].Start // Equal instants may differ via ==
		if got[i] != want[i] {
			t.Errorf("bucket %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestJoinMatchesUnsplitBucket(t *testing.T) {
	const width = 60 * time.Second
	transitions := []struct {
		name    string
		kind    model.ResourceKind
		changes []model.Transition
	}{
		{
			name: "right-only transitions",
			kind: model.KindMonitor,
			changes: []model.Transition{
				tr(35*time.Second, "", model.StateUp),
				tr(50*time.Second, model.StateUp, model.StateDown),
			},
		},
		{
			name: "carried state across mid",
			kind: model.KindMonitor,
			changes: []model.Transition{
				tr(5*time.Second, "", model.StateUp),
				tr(45*time.Second, model.StateUp, model.StateDown),
			},
		},
		{
			name: "single transition at mid",
			kind: model.KindMonitor,
			changes: []model.Transition{
				tr(5*time.Second, "", model.StateUp),
				tr(30*time.Second, model.StateUp, model.StateDown),
			},
		},
		{
			name: "same-second transitions at mid",
			kind: model.KindMonitor,
			changes: []model.Transition{
				tr(5*time.Second, "", model.StateUp),
				tr(30*time.Second, model.StateUp, model.StateDegraded),
				tr(30*time.Second, model.StateDegraded, model.StateDown),
			},
		},
		{
			name: "group kind",
			kind: model.KindGroup,
			changes: func() []model.Transition {
				rows := []model.Transition{
					tr(5*time.Second, "", model.StateUp),
					tr(45*time.Second, model.StateUp, model.StateDown),
				}
				for i := range rows {
					rows[i].ResourceKind = model.KindGroup
				}
				return rows
			}(),
		},
	}
	sampleCases := []struct {
		name    string
		samples []time.Time
	}{
		{"0+0", nil},
		{"1+0", obs(10 * time.Second)},
		{"0+1", obs(40 * time.Second)},
		{"1+1", obs(29*time.Second, 30*time.Second)},
		{"2+0", obs(5*time.Second, 15*time.Second)},
		{"duplicate 2+0", obs(5*time.Second, 5*time.Second)},
		{"duplicate 0+2", obs(35*time.Second, 35*time.Second)},
		{"2+1", obs(0, 10*time.Second, 40*time.Second)},
		{"1+2", obs(10*time.Second, 35*time.Second, 50*time.Second)},
		{"2+2 left gap wins", obs(0, 25*time.Second, 35*time.Second, 40*time.Second)},
		{"3+2 right gap wins", obs(0, time.Second, 28*time.Second, 30*time.Second, 59*time.Second)},
		{"2+2 cross gap wins", obs(0, 5*time.Second, 50*time.Second, 55*time.Second)},
	}
	for _, tc := range transitions {
		t.Run(tc.name, func(t *testing.T) {
			for _, sc := range sampleCases {
				t.Run(sc.name, func(t *testing.T) {
					full := Buckets(tc.kind, tc.changes, sc.samples, base, at(width), width)
					parts := Buckets(tc.kind, tc.changes, sc.samples, base, at(width), width/2)
					checkBuckets(t, []Bucket{Join(parts[0], parts[1])}, full)
				})
			}
		})
	}

	t.Run("uneven splits", func(t *testing.T) {
		changes := []model.Transition{
			tr(5*time.Second, "", model.StateUp),
			tr(45*time.Second, model.StateUp, model.StateDown),
		}
		samples := obs(0, time.Second, 20*time.Second, 59*time.Second)
		for _, mid := range []time.Duration{time.Second, 59 * time.Second} {
			full := Buckets(model.KindMonitor, changes, samples, base, at(width), width)
			left := Buckets(model.KindMonitor, changes, samples, base, at(mid), mid)
			right := Buckets(model.KindMonitor, changes, samples, at(mid), at(width), width-mid)
			checkBuckets(t, []Bucket{Join(left[0], right[0])}, full)
		}
	})

	t.Run("three-way split and associativity", func(t *testing.T) {
		changes := []model.Transition{
			tr(5*time.Second, "", model.StateUp),
			tr(25*time.Second, model.StateUp, model.StateDown),
			tr(50*time.Second, model.StateDown, model.StateUp),
		}
		for _, sc := range []struct {
			name    string
			samples []time.Time
		}{
			{"all empty", nil},
			{"left only", obs(5 * time.Second)},
			{"empty middle 1+0+1", obs(5*time.Second, 45*time.Second)},
			{"empty middle 2+0+2", obs(0, 10*time.Second, 45*time.Second, 55*time.Second)},
			{"one per part", obs(5*time.Second, 25*time.Second, 55*time.Second)},
		} {
			t.Run(sc.name, func(t *testing.T) {
				full := Buckets(model.KindMonitor, changes, sc.samples, base, at(width), width)
				parts := Buckets(model.KindMonitor, changes, sc.samples, base, at(width), width/3)
				leftAssoc := Join(Join(parts[0], parts[1]), parts[2])
				rightAssoc := Join(parts[0], Join(parts[1], parts[2]))
				checkBuckets(t, []Bucket{leftAssoc}, full)
				checkBuckets(t, []Bucket{rightAssoc}, full)
			})
		}
	})
}

func TestJoinZeroObservationEdges(t *testing.T) {
	cases := []struct {
		name  string
		parts []Bucket
		want  Bucket
	}{
		{
			name: "left missing both edges, right valid",
			parts: []Bucket{
				{Start: at(0), Up: 30, MaxGap: 30, Observations: 1},
				{Start: at(30 * time.Second), Up: 30, MaxGap: 30, Observations: 1,
					FirstObservationAt: at(40 * time.Second), LastObservationAt: at(40 * time.Second)},
			},
			want: Bucket{Start: at(0), Up: 60, MaxGap: 60, Observations: 2,
				LastObservationAt: at(40 * time.Second)},
		},
		{
			name: "left valid single, right missing both edges",
			parts: []Bucket{
				{Start: at(0), Up: 30, MaxGap: 30, Observations: 1,
					FirstObservationAt: at(10 * time.Second), LastObservationAt: at(10 * time.Second)},
				{Start: at(30 * time.Second), Up: 30, MaxGap: 30, Observations: 1},
			},
			want: Bucket{Start: at(0), Up: 60, MaxGap: 60, Observations: 2,
				FirstObservationAt: at(10 * time.Second)},
		},
		{
			name: "left valid multi, right missing both edges",
			parts: []Bucket{
				{Start: at(0), Up: 30, MaxGap: 10, Observations: 2,
					FirstObservationAt: at(0), LastObservationAt: at(10 * time.Second)},
				{Start: at(30 * time.Second), Up: 30, MaxGap: 30, Observations: 1},
			},
			want: Bucket{Start: at(0), Up: 60, MaxGap: 10, Observations: 3,
				FirstObservationAt: at(0)},
		},
		{
			name: "missing middle edges do not corrupt subsequent join",
			parts: []Bucket{
				{Start: at(0), Up: 30, MaxGap: 10, Observations: 2,
					FirstObservationAt: at(0), LastObservationAt: at(10 * time.Second)},
				{Start: at(30 * time.Second), Up: 30, MaxGap: 30, Observations: 1},
				{Start: at(60 * time.Second), Up: 30, MaxGap: 30, Observations: 1,
					FirstObservationAt: at(70 * time.Second), LastObservationAt: at(70 * time.Second)},
			},
			want: Bucket{Start: at(0), Up: 90, MaxGap: 10, Observations: 4,
				FirstObservationAt: at(0), LastObservationAt: at(70 * time.Second)},
		},
		{
			name: "left missing first edge only",
			parts: []Bucket{
				{Start: at(0), Up: 30, MaxGap: 30, Observations: 1,
					LastObservationAt: at(20 * time.Second)},
				{Start: at(30 * time.Second), Up: 30, MaxGap: 30, Observations: 1,
					FirstObservationAt: at(40 * time.Second), LastObservationAt: at(40 * time.Second)},
			},
			want: Bucket{Start: at(0), Up: 60, MaxGap: 60, Observations: 2,
				LastObservationAt: at(40 * time.Second)},
		},
		{
			name: "left missing last edge only",
			parts: []Bucket{
				{Start: at(0), Up: 30, MaxGap: 30, Observations: 1,
					FirstObservationAt: at(10 * time.Second)},
				{Start: at(30 * time.Second), Up: 30, MaxGap: 30, Observations: 1,
					FirstObservationAt: at(40 * time.Second), LastObservationAt: at(40 * time.Second)},
			},
			want: Bucket{Start: at(0), Up: 60, MaxGap: 60, Observations: 2,
				FirstObservationAt: at(10 * time.Second), LastObservationAt: at(40 * time.Second)},
		},
		{
			name: "left missing edges, right valid multi",
			parts: []Bucket{
				{Start: at(0), Up: 30, MaxGap: 30, Observations: 1},
				{Start: at(30 * time.Second), Up: 30, MaxGap: 10, Observations: 2,
					FirstObservationAt: at(35 * time.Second), LastObservationAt: at(45 * time.Second)},
			},
			want: Bucket{Start: at(0), Up: 60, MaxGap: 10, Observations: 3,
				LastObservationAt: at(45 * time.Second)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.parts[0]
			for _, part := range tc.parts[1:] {
				got = Join(got, part)
			}
			checkBuckets(t, []Bucket{got}, []Bucket{tc.want})
		})
	}
}

func TestJoinInvertedObservationEdges(t *testing.T) {
	first := Bucket{
		Start: at(0), Up: 30, MaxGap: 10, Observations: 2,
		FirstObservationAt: at(10 * time.Second), LastObservationAt: at(20 * time.Second),
	}
	inverted := Bucket{
		Start: at(30 * time.Second), Up: 30, MaxGap: 30, Observations: 1,
		FirstObservationAt: at(15 * time.Second), LastObservationAt: at(15 * time.Second),
	}
	third := Bucket{
		Start: at(60 * time.Second), Up: 30, MaxGap: 30, Observations: 1,
		FirstObservationAt: at(70 * time.Second), LastObservationAt: at(70 * time.Second),
	}

	joined := Join(first, inverted)
	checkBuckets(t, []Bucket{joined}, []Bucket{{
		Start: at(0), Up: 60, MaxGap: 10, Observations: 3,
		FirstObservationAt: at(10 * time.Second), LastObservationAt: at(20 * time.Second),
	}})
	checkBuckets(t, []Bucket{Join(joined, third)}, []Bucket{{
		Start: at(0), Up: 90, MaxGap: 50, Observations: 4,
		FirstObservationAt: at(10 * time.Second), LastObservationAt: at(70 * time.Second),
	}})

	t.Run("overlapping does not advance LastObservationAt", func(t *testing.T) {
		right := Bucket{
			Start: at(30 * time.Second), Up: 30, MaxGap: 10, Observations: 3,
			FirstObservationAt: at(5 * time.Second), LastObservationAt: at(25 * time.Second),
		}
		overlapThird := Bucket{
			Start: at(60 * time.Second), Up: 30, MaxGap: 30, Observations: 1,
			FirstObservationAt: at(30 * time.Second), LastObservationAt: at(30 * time.Second),
		}
		ovJoined := Join(first, right)
		checkBuckets(t, []Bucket{ovJoined}, []Bucket{{
			Start: at(0), Up: 60, MaxGap: 10, Observations: 5,
			FirstObservationAt: at(10 * time.Second), LastObservationAt: at(20 * time.Second),
		}})
		checkBuckets(t, []Bucket{Join(ovJoined, overlapThird)}, []Bucket{{
			Start: at(0), Up: 90, MaxGap: 10, Observations: 6,
			FirstObservationAt: at(10 * time.Second), LastObservationAt: at(30 * time.Second),
		}})
	})

	t.Run("intra-bucket inverted clears boundary", func(t *testing.T) {
		intraInverted := Bucket{
			Start: at(30 * time.Second), Up: 30, MaxGap: 10, Observations: 2,
			FirstObservationAt: at(25 * time.Second), LastObservationAt: at(15 * time.Second),
		}
		intraJoined := Join(first, intraInverted)
		checkBuckets(t, []Bucket{intraJoined}, []Bucket{{
			Start: at(0), Up: 60, MaxGap: 10, Observations: 4,
			FirstObservationAt: at(10 * time.Second),
		}})
		checkBuckets(t, []Bucket{Join(intraJoined, third)}, []Bucket{{
			Start: at(0), Up: 90, MaxGap: 10, Observations: 5,
			FirstObservationAt: at(10 * time.Second), LastObservationAt: at(70 * time.Second),
		}})
	})
}

// 1. A bucket holding one state: the anchor transition at the window start
// carries its state across the whole bucket.
func TestBucketsSingleState(t *testing.T) {
	got := Buckets(model.KindMonitor,
		[]model.Transition{tr(0, "", model.StateUp)}, nil,
		at(0), at(time.Hour), time.Hour)
	want := []Bucket{{Start: at(0), Up: 3600, MaxGap: 3600}}
	checkBuckets(t, got, want)
}

// 2. A change mid-bucket splits its seconds, and the sums still equal the
// bucket width.
func TestBucketsChangeMidBucket(t *testing.T) {
	got := Buckets(model.KindMonitor, []model.Transition{
		tr(0, "", model.StateUp),
		tr(20*time.Minute, model.StateUp, model.StateDown),
	}, nil, at(0), at(time.Hour), time.Hour)
	want := []Bucket{{Start: at(0), Up: 1200, Down: 2400, MaxGap: 3600}}
	checkBuckets(t, got, want)
}

// 3. A state crossing a bucket boundary is split at the edge: each side counts
// only its own seconds.
func TestBucketsCrossesBoundary(t *testing.T) {
	got := Buckets(model.KindMonitor, []model.Transition{
		tr(0, "", model.StateUp),
		tr(90*time.Minute, model.StateUp, model.StateDown),
	}, nil, at(0), at(2*time.Hour), time.Hour)
	want := []Bucket{
		{Start: at(0), Up: 3600, MaxGap: 3600},
		{Start: at(time.Hour), Up: 1800, Down: 1800, MaxGap: 3600},
	}
	checkBuckets(t, got, want)
}

// 4. With no anchor, time before the first transition is UNKNOWN, not absent
// and not available (§8.3).
func TestBucketsUnknownPrefix(t *testing.T) {
	got := Buckets(model.KindMonitor,
		[]model.Transition{tr(30*time.Minute, "", model.StateUp)}, nil,
		at(0), at(time.Hour), time.Hour)
	want := []Bucket{{Start: at(0), Up: 1800, Unknown: 1800, MaxGap: 3600}}
	checkBuckets(t, got, want)
}

// 5. UNKNOWN is its own column and an explicit UNKNOWN state is not counted as
// downtime.
func TestBucketsExplicitUnknown(t *testing.T) {
	got := Buckets(model.KindMonitor, []model.Transition{
		tr(0, "", model.StateUnknown),
		tr(15*time.Minute, model.StateUnknown, model.StateUp),
	}, nil, at(0), at(time.Hour), time.Hour)
	want := []Bucket{{Start: at(0), Up: 2700, Unknown: 900, MaxGap: 3600}}
	checkBuckets(t, got, want)
}

// 6. DEGRADED is availability (§8.3).
func TestBucketsDegradedCountsAsUp(t *testing.T) {
	got := Buckets(model.KindMonitor,
		[]model.Transition{tr(0, "", model.StateDegraded)}, nil,
		at(0), at(time.Hour), time.Hour)
	want := []Bucket{{Start: at(0), Up: 3600, MaxGap: 3600}}
	checkBuckets(t, got, want)
}

// 7. MaxGap: fewer than two observations make it the bucket width; with two or
// more it is the longest consecutive gap inside the bucket. An observation on a
// boundary belongs to the bucket that starts there.
func TestBucketsObservationGap(t *testing.T) {
	anchor := []model.Transition{tr(0, "", model.StateUp)}
	cases := []struct {
		name string
		obs  []time.Time
		want []Bucket
	}{
		{
			name: "none",
			obs:  nil,
			want: []Bucket{
				{Start: at(0), Up: 3600, MaxGap: 3600},
				{Start: at(time.Hour), Up: 3600, MaxGap: 3600},
			},
		},
		{
			name: "one",
			obs:  obs(10 * time.Minute),
			want: []Bucket{
				{Start: at(0), Up: 3600, MaxGap: 3600, Observations: 1,
					FirstObservationAt: at(10 * time.Minute), LastObservationAt: at(10 * time.Minute)},
				{Start: at(time.Hour), Up: 3600, MaxGap: 3600},
			},
		},
		{
			name: "two",
			obs:  obs(10*time.Minute, 20*time.Minute),
			want: []Bucket{
				{Start: at(0), Up: 3600, MaxGap: 600, Observations: 2,
					FirstObservationAt: at(10 * time.Minute), LastObservationAt: at(20 * time.Minute)},
				{Start: at(time.Hour), Up: 3600, MaxGap: 3600},
			},
		},
		{
			name: "boundary belongs to the next bucket",
			obs:  obs(time.Hour, time.Hour+10*time.Minute),
			want: []Bucket{
				{Start: at(0), Up: 3600, MaxGap: 3600},
				{Start: at(time.Hour), Up: 3600, MaxGap: 600, Observations: 2,
					FirstObservationAt: at(time.Hour), LastObservationAt: at(time.Hour + 10*time.Minute)},
			},
		},
		{
			name: "three, longest wins",
			obs:  obs(0, 10*time.Minute, 40*time.Minute),
			want: []Bucket{
				{Start: at(0), Up: 3600, MaxGap: 1800, Observations: 3,
					FirstObservationAt: at(0), LastObservationAt: at(40 * time.Minute)},
				{Start: at(time.Hour), Up: 3600, MaxGap: 3600},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Buckets(model.KindMonitor, anchor, tc.obs, at(0), at(2*time.Hour), time.Hour)
			checkBuckets(t, got, tc.want)
		})
	}
}

// 8. Empty input still describes the window: a bucket with no transitions and
// no observations is entirely UNKNOWN, and its columns total the bucket width.
func TestBucketsEmptyInput(t *testing.T) {
	got := Buckets(model.KindMonitor, nil, nil, at(0), at(time.Hour), time.Hour)
	want := []Bucket{{Start: at(0), Unknown: 3600, MaxGap: 3600}}
	checkBuckets(t, got, want)
}

// 9. Degenerate arguments return no buckets rather than a fabricated one.
func TestBucketsDegenerateWindow(t *testing.T) {
	cases := []struct {
		name   string
		from   time.Time
		to     time.Time
		bucket time.Duration
	}{
		{"zero bucket", at(0), at(time.Hour), 0},
		{"negative bucket", at(0), at(time.Hour), -time.Hour},
		{"empty window", at(0), at(0), time.Hour},
		{"inverted window", at(time.Hour), at(0), time.Hour},
		{"shorter than one bucket", at(0), at(30 * time.Minute), time.Hour},
	}
	for _, tc := range cases {
		if got := Buckets(model.KindMonitor, nil, nil, tc.from, tc.to, tc.bucket); len(got) != 0 {
			t.Errorf("%s: got %d buckets, want none: %+v", tc.name, len(got), got)
		}
	}
}

// 10. Only closed buckets are returned; the partial bucket containing "now" is
// left out so a published number is never provisional.
func TestBucketsExcludesPartialBucket(t *testing.T) {
	got := Buckets(model.KindMonitor, []model.Transition{tr(0, "", model.StateUp)}, nil,
		at(0), at(90*time.Minute), time.Hour)
	if len(got) != 1 || !got[0].Start.Equal(at(0)) {
		t.Fatalf("got %+v, want exactly the closed [0,1h) bucket", got)
	}

	full := Buckets(model.KindMonitor, []model.Transition{tr(0, "", model.StateUp)}, nil,
		at(0), at(2*time.Hour), time.Hour)
	if len(full) != 2 {
		t.Errorf("two closed buckets: got %d, want 2", len(full))
	}
}

// 11. Multi-bucket split across several transitions.
func TestBucketsMultiBucket(t *testing.T) {
	got := Buckets(model.KindMonitor, []model.Transition{
		tr(0, "", model.StateUp),
		tr(45*time.Minute, model.StateUp, model.StateDown),
		tr(2*time.Hour, model.StateDown, model.StateUp),
	}, obs(5*time.Minute, 50*time.Minute, 2*time.Hour+5*time.Minute),
		at(0), at(3*time.Hour), time.Hour)
	want := []Bucket{
		{Start: at(0), Up: 2700, Down: 900, MaxGap: 2700, Observations: 2,
			FirstObservationAt: at(5 * time.Minute), LastObservationAt: at(50 * time.Minute)},
		{Start: at(time.Hour), Down: 3600, MaxGap: 3600},
		{Start: at(2 * time.Hour), Up: 3600, MaxGap: 3600, Observations: 1,
			FirstObservationAt: at(2*time.Hour + 5*time.Minute),
			LastObservationAt:  at(2*time.Hour + 5*time.Minute)},
	}
	checkBuckets(t, got, want)
}

// 12. Agreement with internal/history: for the same evidence over the same
// closed window, both count up, down and unknown seconds identically (§8.3).
func TestBucketsAgreesWithHistory(t *testing.T) {
	// The anchor transition is passed to both: Buckets treats it as the state
	// carried into the window, history takes it as prev.
	prev := tr(-time.Hour, "", model.StateUp)
	rows := []model.Transition{
		tr(20*time.Minute, model.StateUp, model.StateDown),
		tr(50*time.Minute, model.StateDown, model.StateUp),
		tr(80*time.Minute, model.StateUp, model.StateDegraded),
		tr(125*time.Minute, model.StateDegraded, model.StateUnknown),
	}
	observations := obs(5*time.Minute, 25*time.Minute, 55*time.Minute,
		70*time.Minute, 130*time.Minute, 170*time.Minute)

	from, to := at(0), at(3*time.Hour)
	buckets := Buckets(model.KindMonitor, append([]model.Transition{prev}, rows...), observations, from, to, time.Hour)

	var up, down, unknown int64
	for _, b := range buckets {
		up += b.Up
		down += b.Down
		unknown += b.Unknown
		if b.Up+b.Down+b.Unknown != 3600 {
			t.Errorf("bucket %s totals %d seconds, want 3600", b.Start, b.Up+b.Down+b.Unknown)
		}
	}

	sum := history.FromTransitions(&prev, rows, observations, history.Window{From: from, To: to})
	var hUp, hDown, hUnknown int64
	for _, iv := range sum.Intervals {
		d := int64(iv.To.Sub(iv.From) / time.Second)
		switch iv.State {
		case model.StateUp, model.StateDegraded:
			hUp += d
		case model.StateDown:
			hDown += d
		default:
			hUnknown += d
		}
	}

	if up != hUp || down != hDown || unknown != hUnknown {
		t.Errorf("rollup up/down/unknown = %d/%d/%d, history = %d/%d/%d",
			up, down, unknown, hUp, hDown, hUnknown)
	}
}
