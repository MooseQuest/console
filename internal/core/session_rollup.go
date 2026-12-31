package core

import (
	"fmt"
	"time"
)

// DayLayout is the layout of a rollup day, a calendar date in the server's
// local time zone.
const DayLayout = "2006-01-02"

// SessionDay is one daily rollup row: the sessions of one machine whose
// last_event_at falls on one local day, split by cost source. It holds counts
// and sums only, never a name, repo, worktree or session id.
type SessionDay struct {
	Machine string
	// Day is the server-local calendar day, "YYYY-MM-DD".
	Day string
	// CostSource is where the summed cost came from; empty means unknown.
	CostSource string

	Sessions            int64
	CostUSDEst          float64
	TokensIn            int64
	TokensOut           int64
	TokensCacheRead     int64
	TokensCacheCreation int64

	// Finalized is true once the day left the retention window. A finalized
	// day is never recomputed.
	Finalized bool
	// ComputedAt is the server clock when the row was written.
	ComputedAt time.Time
}

// LocalDay returns the calendar day of t in loc as "YYYY-MM-DD".
func LocalDay(t time.Time, loc *time.Location) string {
	return t.In(loc).Format(DayLayout)
}

// civilDay formats the calendar date y-m-d, normalizing out-of-range month
// and day values (day 0 is the last day of the previous month). Calendar
// arithmetic runs in UTC at noon so a zone's DST rules never shift a date.
func civilDay(y int, m time.Month, d int) string {
	return time.Date(y, m, d, 12, 0, 0, 0, time.UTC).Format(DayLayout)
}

// DayBounds returns the half-open interval [from, to) of the local day, as
// instants. Built with time.Date, so a 23-hour or 25-hour DST day is exact.
func DayBounds(day string, loc *time.Location) (from, to time.Time, err error) {
	d, err := time.Parse(DayLayout, day)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid day %q: want YYYY-MM-DD", day)
	}
	y, m, dd := d.Date()
	return time.Date(y, m, dd, 0, 0, 0, 0, loc), time.Date(y, m, dd+1, 0, 0, 0, 0, loc), nil
}

// AddDays returns the calendar day n days after day (n may be negative).
func AddDays(day string, n int) (string, error) {
	d, err := time.Parse(DayLayout, day)
	if err != nil {
		return "", fmt.Errorf("invalid day %q: want YYYY-MM-DD", day)
	}
	y, m, dd := d.Date()
	return civilDay(y, m, dd+n), nil
}

// SessionCutoff returns the retention cutoff: local midnight of the day that
// is days before today in loc. Sessions whose last_event_at is earlier are out
// of the window. It also returns that day as "YYYY-MM-DD".
func SessionCutoff(now time.Time, days int, loc *time.Location) (cutoff time.Time, day string) {
	y, m, d := now.In(loc).Date()
	return time.Date(y, m, d-days, 0, 0, 0, 0, loc), civilDay(y, m, d-days)
}
