package store

import (
	"fmt"
	"time"
)

// timeFormat is the one timestamp form the database stores: RFC 3339, UTC
// (§6.6, §8.1, §10.1).
const timeFormat = time.RFC3339

// FormatTime renders t as the canonical persisted timestamp: RFC 3339, UTC,
// second precision.
//
// Truncation is downward and deliberate. A stored second is the second in which
// the observation happened, never the second after it, so a clock reading
// carrying sub-second precision — the real clock always does — cannot be
// rounded forward past an interval boundary. Second precision is also what
// makes a stored timestamp comparable as text (state_intervals rows are ordered
// by start_at), and what makes FormatTime's output byte-identical for the same
// instant regardless of the caller's location.
//
// It is exported because every writer in the system must produce exactly this
// form: a second formatter is a second format waiting to disagree.
func FormatTime(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(timeFormat)
}

// FormatTimeCeil renders t in the same canonical form as FormatTime, but rounds
// a sub-second remainder UP to the next whole second instead of down.
//
// It exists for future deadlines, next_attempt_at above all. A deadline stored
// with the downward truncation can fire up to a second before the delay actually
// elapsed — a retry one tick early — while rounding up can delay it by less than
// a second, which is the safe direction. Recorded instants (At, DeliveredAt) must
// keep using FormatTime: they say when something happened and must never round
// forward.
func FormatTimeCeil(t time.Time) string {
	return CeilTime(t).Format(timeFormat)
}

// CeilTime returns the earliest whole UTC second at or after a deadline.
func CeilTime(t time.Time) time.Time {
	t = t.UTC()
	if t.Nanosecond() != 0 {
		return t.Truncate(time.Second).Add(time.Second)
	}
	return t.Truncate(time.Second)
}

// ParseTime decodes a timestamp written by FormatTime and returns it in UTC.
//
// A non-UTC RFC 3339 offset is accepted and converted rather than rejected: the
// database never contains one (FormatTime cannot emit one), so an offset here
// can only come from a hand-written row or another tool, and converting it is
// safer than refusing to read it. Go's RFC 3339 parser also accepts fractional
// seconds; those are read as they are, since refusing a readable timestamp
// would fail a whole snapshot over one externally written row. FormatTime
// re-normalises such a value to whole seconds the next time it is written.
func ParseTime(s string) (time.Time, error) {
	t, err := time.Parse(timeFormat, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("store: parse time %q: %w", s, err)
	}
	return t.UTC(), nil
}
