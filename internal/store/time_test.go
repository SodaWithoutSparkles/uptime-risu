package store

import (
	"strings"
	"testing"
	"time"
)

// 7b. FormatTimeCeil is the future-deadline counterpart of FormatTime: it
// rounds a sub-second remainder up to the next whole second so a stored
// deadline is never earlier than the instant asked for.
func TestFormatTimeCeil(t *testing.T) {
	tests := []struct {
		name string
		in   time.Time
		want string
	}{
		{
			name: "whole second stays",
			in:   time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC),
			want: "2026-10-18T12:00:00Z",
		},
		{
			name: "1ns rounds up",
			in:   time.Date(2026, 10, 18, 12, 0, 0, 1, time.UTC),
			want: "2026-10-18T12:00:01Z",
		},
		{
			name: "999ms rounds up",
			in:   time.Date(2026, 10, 18, 12, 0, 0, 999_999_999, time.UTC),
			want: "2026-10-18T12:00:01Z",
		},
		{
			name: "non-UTC location is rendered in UTC",
			in:   time.Date(2026, 10, 18, 14, 0, 0, 500_000_000, time.FixedZone("CEST", 2*60*60)),
			want: "2026-10-18T12:00:01Z",
		},
		{
			name: "midnight rollover",
			in:   time.Date(2026, 10, 18, 23, 59, 59, 500_000_000, time.UTC),
			want: "2026-10-19T00:00:00Z",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatTimeCeil(tc.in); got != tc.want {
				t.Fatalf("FormatTimeCeil(%v) = %q, want %q", tc.in, got, tc.want)
			}
			back, err := ParseTime(tc.want)
			if err != nil {
				t.Fatalf("ParseTime(%q): %v", tc.want, err)
			}
			if back.Before(tc.in) {
				t.Errorf("FormatTimeCeil(%v) = %v, which is earlier than the input", tc.in, back)
			}
		})
	}
}

// TestCeilTime checks CeilTime directly across zero values, monotonic clock
// stripping on both whole and fractional seconds, UTC conversion, and the year
// 9999 boundary.
func TestCeilTime(t *testing.T) {
	t.Run("zero time stays zero without monotonic reading", func(t *testing.T) {
		got := CeilTime(time.Time{})
		if !got.IsZero() {
			t.Fatalf("CeilTime(zero) = %v, want zero time", got)
		}
		if got.Location() != time.UTC {
			t.Errorf("CeilTime(zero) location = %v, want UTC", got.Location())
		}
		if strings.Contains(got.String(), "m=") {
			t.Errorf("CeilTime(zero) = %q, want monotonic reading stripped", got.String())
		}
	})

	t.Run("whole second strips monotonic reading", func(t *testing.T) {
		now := time.Now()
		whole := now.Add(-time.Duration(now.Nanosecond()))
		if !strings.Contains(whole.String(), "m=") {
			t.Fatalf("input %q lacks a monotonic reading", whole.String())
		}
		got := CeilTime(whole)
		want := whole.UTC().Truncate(time.Second)
		if got != want {
			t.Fatalf("CeilTime(%q) = %q, want %q", whole.String(), got.String(), want.String())
		}
		if got.Location() != time.UTC {
			t.Errorf("CeilTime location = %v, want UTC", got.Location())
		}
		if strings.Contains(got.String(), "m=") {
			t.Errorf("CeilTime(%q) = %q, want monotonic reading stripped", whole.String(), got.String())
		}
	})

	t.Run("fractional second rounds up and strips monotonic reading", func(t *testing.T) {
		now := time.Now()
		frac := now.Add(time.Duration(500_000_000 - now.Nanosecond()))
		if !strings.Contains(frac.String(), "m=") {
			t.Fatalf("input %q lacks a monotonic reading", frac.String())
		}
		got := CeilTime(frac)
		want := frac.UTC().Truncate(time.Second).Add(time.Second)
		if got != want {
			t.Fatalf("CeilTime(%q) = %q, want %q", frac.String(), got.String(), want.String())
		}
		if got.Location() != time.UTC {
			t.Errorf("CeilTime location = %v, want UTC", got.Location())
		}
		if strings.Contains(got.String(), "m=") {
			t.Errorf("CeilTime(%q) = %q, want monotonic reading stripped", frac.String(), got.String())
		}
	})

	tests := []struct {
		name string
		in   time.Time
		want time.Time
	}{
		{
			name: "non-UTC whole second converts to UTC",
			in:   time.Date(2026, 10, 18, 14, 0, 0, 0, time.FixedZone("CEST", 2*60*60)),
			want: time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC),
		},
		{
			name: "non-UTC fractional second converts to UTC and rounds up",
			in:   time.Date(2026, 10, 18, 14, 0, 0, 500_000_000, time.FixedZone("CEST", 2*60*60)),
			want: time.Date(2026, 10, 18, 12, 0, 1, 0, time.UTC),
		},
		{
			name: "year 9999 whole second stays at max",
			in:   time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
			want: time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		},
		{
			name: "year 9999 fractional second rolls into year 10000",
			in:   time.Date(9999, 12, 31, 23, 59, 59, 1, time.UTC),
			want: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CeilTime(tc.in)
			if !got.Equal(tc.want) {
				t.Fatalf("CeilTime(%v) = %v, want %v", tc.in, got, tc.want)
			}
			if got.Location() != time.UTC {
				t.Errorf("CeilTime(%v) location = %v, want UTC", tc.in, got.Location())
			}
		})
	}
}

// 8. FormatTime produces exactly RFC 3339, UTC, at second precision, truncating
// downwards; ParseTime inverts it and returns UTC (§10.1).
func TestFormatTimeParseTime(t *testing.T) {
	tests := []struct {
		name string
		in   time.Time
		want string
	}{
		{
			name: "whole second stays",
			in:   time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC),
			want: "2026-10-18T12:00:00Z",
		},
		{
			name: "999ms truncates down, never up",
			in:   time.Date(2026, 10, 18, 12, 0, 0, 999_999_999, time.UTC),
			want: "2026-10-18T12:00:00Z",
		},
		{
			name: "non-UTC location is rendered in UTC",
			in:   time.Date(2026, 10, 18, 14, 0, 0, 0, time.FixedZone("CEST", 2*60*60)),
			want: "2026-10-18T12:00:00Z",
		},
		{
			name: "epoch",
			in:   time.Unix(0, 0).UTC(),
			want: "1970-01-01T00:00:00Z",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatTime(tc.in); got != tc.want {
				t.Fatalf("FormatTime(%v) = %q, want %q", tc.in, got, tc.want)
			}
			back, err := ParseTime(tc.want)
			if err != nil {
				t.Fatalf("ParseTime(%q): %v", tc.want, err)
			}
			if !back.Equal(tc.in.Truncate(time.Second)) {
				t.Errorf("round-trip = %v, want %v", back, tc.in.Truncate(time.Second))
			}
			if back.Location() != time.UTC {
				t.Errorf("ParseTime location = %v, want UTC", back.Location())
			}
			// FormatTime(ParseTime(s)) == s: the two functions agree on one
			// canonical form, which is what lets stored text be compared.
			if again := FormatTime(back); again != tc.want {
				t.Errorf("FormatTime(ParseTime(%q)) = %q", tc.want, again)
			}
		})
	}

	// An offset in the input is converted, not rejected: no writer produces
	// one, so seeing one means an external tool wrote the row.
	utc, err := ParseTime("2026-10-18T12:00:00+02:00")
	if err != nil {
		t.Fatalf("ParseTime with an offset: %v", err)
	}
	if want := time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC); !utc.Equal(want) {
		t.Errorf("ParseTime(+02:00) = %v, want %v", utc, want)
	}

	// Fractional seconds are readable (Go's RFC 3339 parser accepts them) but
	// are never written, and are normalised away on the next write.
	if frac, err := ParseTime("2026-10-18T12:00:00.500Z"); err != nil {
		t.Errorf("ParseTime with fractional seconds: %v", err)
	} else if got := FormatTime(frac); got != "2026-10-18T12:00:00Z" {
		t.Errorf("FormatTime(ParseTime(.500Z)) = %q, want it truncated to the second", got)
	}

	for _, bad := range []string{
		"",
		"2026-10-18T12:00:00",  // no zone
		"2026-10-18 12:00:00Z", // space separator
		"12:00:00Z",
		"tomorrow",
	} {
		if got, err := ParseTime(bad); err == nil {
			t.Errorf("ParseTime(%q) = %v, want an error", bad, got)
		}
	}
}
