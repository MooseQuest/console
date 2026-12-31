package config

import (
	"strings"
	"testing"
	"time"
)

func TestCheckRetentionEnv(t *testing.T) {
	for _, tc := range []struct {
		name, days, rows string
		wantDays, wantRw int
		wantErr          string
	}{
		{name: "unset defaults to 30 days, no cap", wantDays: 30},
		{name: "blank", days: "  ", wantDays: 30},
		{name: "explicit", days: "7", wantDays: 7},
		{name: "zero keeps forever", days: "0", wantDays: 0},
		{name: "max", days: "36500", wantDays: 36500},
		{name: "negative", days: "-1", wantErr: "CONSOLE_CHECK_RETENTION_DAYS"},
		{name: "non-numeric", days: "thirty", wantErr: "CONSOLE_CHECK_RETENTION_DAYS"},
		{name: "fractional", days: "1.5", wantErr: "CONSOLE_CHECK_RETENTION_DAYS"},
		{name: "too large", days: "36501", wantErr: "CONSOLE_CHECK_RETENTION_DAYS"},
		{name: "overflow", days: "99999999999999999999", wantErr: "CONSOLE_CHECK_RETENTION_DAYS"},
		{name: "cap", rows: "500", wantDays: 30, wantRw: 500},
		{name: "cap zero", rows: "0", wantDays: 30},
		{name: "cap negative", rows: "-5", wantErr: "CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT"},
		{name: "cap junk", rows: "many", wantErr: "CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT"},
		{name: "cap too large", rows: "100000001", wantErr: "CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAuthEnv(t)
			t.Setenv("CONSOLE_CHECK_RETENTION_DAYS", tc.days)
			t.Setenv("CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT", tc.rows)
			c := FromEnv()
			err := c.Validate()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error naming %s, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.CheckRetentionDays != tc.wantDays || c.CheckMaxRowsPerComponent != tc.wantRw {
				t.Fatalf("days=%d rows=%d, want %d %d", c.CheckRetentionDays, c.CheckMaxRowsPerComponent, tc.wantDays, tc.wantRw)
			}
		})
	}
}

func TestCheckRetentionDefaultsAndWindow(t *testing.T) {
	d := Default()
	if d.CheckRetentionDays != 30 || d.CheckMaxRowsPerComponent != 0 || d.CheckRetention() != 30*24*time.Hour {
		t.Fatalf("defaults = %d days, %d rows, %s", d.CheckRetentionDays, d.CheckMaxRowsPerComponent, d.CheckRetention())
	}
	if (Config{}).CheckRetention() != 0 {
		t.Error("zero retention must be 0 (forever)")
	}
	bad := Default()
	bad.CheckRetentionDays = -1
	if err := bad.Validate(); err == nil {
		t.Error("negative CheckRetentionDays passed Validate")
	}
}
