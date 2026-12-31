package config

import (
	"strings"
	"testing"
)

func TestSessionRetentionEnv(t *testing.T) {
	for _, tc := range []struct {
		name, days, rollup string
		wantDays, wantRoll int
		wantErr            string
	}{
		{name: "unset uses the defaults", wantDays: 30, wantRoll: 365},
		{name: "blank", days: "  ", rollup: " ", wantDays: 30, wantRoll: 365},
		{name: "explicit", days: "7", rollup: "90", wantDays: 7, wantRoll: 90},
		{name: "one day", days: "1", rollup: "1", wantDays: 1, wantRoll: 1},
		{name: "max", days: "36500", rollup: "36500", wantDays: 36500, wantRoll: 36500},
		{name: "zero rejected", days: "0", wantErr: "CONSOLE_SESSION_RETENTION_DAYS"},
		{name: "negative", days: "-3", wantErr: "CONSOLE_SESSION_RETENTION_DAYS"},
		{name: "text", days: "thirty", wantErr: "CONSOLE_SESSION_RETENTION_DAYS"},
		{name: "fractional", days: "1.5", wantErr: "CONSOLE_SESSION_RETENTION_DAYS"},
		{name: "too large", days: "36501", wantErr: "CONSOLE_SESSION_RETENTION_DAYS"},
		{name: "overflow", days: "99999999999999999999", wantErr: "CONSOLE_SESSION_RETENTION_DAYS"},
		{name: "rollup zero rejected", rollup: "0", wantErr: "CONSOLE_SESSION_ROLLUP_RETENTION_DAYS"},
		{name: "rollup negative", rollup: "-1", wantErr: "CONSOLE_SESSION_ROLLUP_RETENTION_DAYS"},
		{name: "rollup text", rollup: "a year", wantErr: "CONSOLE_SESSION_ROLLUP_RETENTION_DAYS"},
		{name: "rollup too large", rollup: "36501", wantErr: "CONSOLE_SESSION_ROLLUP_RETENTION_DAYS"},
		{name: "rollup shorter than sessions", days: "60", rollup: "30", wantErr: "CONSOLE_SESSION_ROLLUP_RETENTION_DAYS"},
		{name: "sessions longer than default rollup", days: "400", wantErr: "CONSOLE_SESSION_ROLLUP_RETENTION_DAYS"},
		{name: "equal windows", days: "30", rollup: "30", wantDays: 30, wantRoll: 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAuthEnv(t)
			t.Setenv("CONSOLE_SESSION_RETENTION_DAYS", tc.days)
			t.Setenv("CONSOLE_SESSION_ROLLUP_RETENTION_DAYS", tc.rollup)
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
			if c.SessionRetentionDays != tc.wantDays || c.SessionRollupRetentionDays != tc.wantRoll {
				t.Fatalf("days=%d rollup=%d, want %d %d", c.SessionRetentionDays, c.SessionRollupRetentionDays, tc.wantDays, tc.wantRoll)
			}
		})
	}
}

func TestSessionRetentionZeroErrorExplainsWhy(t *testing.T) {
	_, err := ParseSessionRetentionDays("0")
	if err == nil || !strings.Contains(err.Error(), "summarized into daily rollups") {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionRetentionDefaultsAndHandBuilt(t *testing.T) {
	d := Default()
	if d.SessionRetentionDays != 30 || d.SessionRollupRetentionDays != 365 {
		t.Fatalf("defaults = %d, %d", d.SessionRetentionDays, d.SessionRollupRetentionDays)
	}
	var c Config // hand-built: zero reads as the default and validates
	if c.EffectiveSessionRetentionDays() != 30 || c.EffectiveSessionRollupRetentionDays() != 365 {
		t.Error("zero must read as the defaults")
	}
	if err := (Config{LogFormat: LogText}).validateSessionRetention(); err != nil {
		t.Errorf("hand-built config rejected: %v", err)
	}
	if err := (Config{SessionRetentionDays: -1}).validateSessionRetention(); err == nil {
		t.Error("negative window must be rejected")
	}
}
