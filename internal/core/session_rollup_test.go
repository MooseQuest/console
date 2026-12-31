package core

import (
	"testing"
	"time"
)

func newYork(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	return loc
}

func TestDayBoundsDST(t *testing.T) {
	loc := newYork(t)
	for _, tc := range []struct {
		day   string
		hours float64
	}{
		{"2026-03-07", 24},
		{"2026-03-08", 23}, // spring forward
		{"2026-03-09", 24},
		{"2026-11-01", 25}, // fall back
	} {
		from, to, err := DayBounds(tc.day, loc)
		if err != nil {
			t.Fatal(err)
		}
		if got := to.Sub(from).Hours(); got != tc.hours {
			t.Errorf("%s: %v hours, want %v", tc.day, got, tc.hours)
		}
		if LocalDay(from, loc) != tc.day || LocalDay(to.Add(-time.Nanosecond), loc) != tc.day {
			t.Errorf("%s: bounds fall on other days", tc.day)
		}
		if LocalDay(to, loc) == tc.day {
			t.Errorf("%s: end is not exclusive", tc.day)
		}
	}
	if _, _, err := DayBounds("2026-13-01", loc); err == nil {
		t.Error("want error for a bad day")
	}
}

func TestSessionCutoffIsLocalMidnight(t *testing.T) {
	loc := newYork(t)
	// 2026-03-10 01:00 local; 30 days back crosses the spring change.
	now := time.Date(2026, 3, 10, 1, 0, 0, 0, loc)
	cutoff, day := SessionCutoff(now, 30, loc)
	if day != "2026-02-08" {
		t.Errorf("day = %s", day)
	}
	if want := time.Date(2026, 2, 8, 0, 0, 0, 0, loc); !cutoff.Equal(want) {
		t.Errorf("cutoff = %v, want %v", cutoff, want)
	}
	// Across the change itself: 3 days back from 2026-03-10 is 03-07 midnight,
	// which is 24 hours-plus-one before 03-10 midnight in elapsed time.
	c2, d2 := SessionCutoff(now, 2, loc)
	if d2 != "2026-03-08" || c2.Hour() != 0 || c2.Minute() != 0 {
		t.Errorf("cutoff = %v (%s)", c2, d2)
	}
	if got := time.Date(2026, 3, 10, 0, 0, 0, 0, loc).Sub(c2).Hours(); got != 47 {
		t.Errorf("elapsed = %v hours, want 47 (a 23-hour day inside the window)", got)
	}
}

func TestAddDays(t *testing.T) {
	for _, tc := range []struct {
		day  string
		n    int
		want string
	}{
		{"2026-03-01", -1, "2026-02-28"},
		{"2026-12-31", 1, "2027-01-01"},
		{"2028-03-01", -1, "2028-02-29"},
	} {
		got, err := AddDays(tc.day, tc.n)
		if err != nil || got != tc.want {
			t.Errorf("AddDays(%s,%d) = %s, %v; want %s", tc.day, tc.n, got, err, tc.want)
		}
	}
}
