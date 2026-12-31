package config

import (
	"strings"
	"testing"
	"time"
)

func TestStaleSweepIntervalFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		set     bool
		want    time.Duration
		wantErr bool
	}{
		{"unset", "", false, 30 * time.Second, false},
		{"blank", "  ", true, 30 * time.Second, false},
		{"zero disables", "0", true, 0, false},
		{"zero with unit", "0s", true, 0, false},
		{"five seconds", "5s", true, 5 * time.Second, false},
		{"minimum", "1s", true, time.Second, false},
		{"maximum", "24h", true, 24 * time.Hour, false},
		{"below minimum", "500ms", true, 0, true},
		{"not a duration", "abc", true, 0, true},
		{"bare number", "30", true, 0, true},
		{"above maximum", "25h", true, 0, true},
		{"negative", "-5s", true, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("CONSOLE_STALE_SWEEP_INTERVAL", tc.env)
			} else {
				t.Setenv("CONSOLE_STALE_SWEEP_INTERVAL", "")
			}
			c := FromEnv()
			err := c.Validate()
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "CONSOLE_STALE_SWEEP_INTERVAL") {
					t.Fatalf("Validate = %v, want an error naming the variable", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.StaleSweepInterval != tc.want {
				t.Fatalf("interval = %s, want %s", c.StaleSweepInterval, tc.want)
			}
		})
	}
}

func TestStaleSweepIntervalDefault(t *testing.T) {
	if got := Default().StaleSweepInterval; got != 30*time.Second {
		t.Fatalf("default = %s", got)
	}
}

func TestValidateRejectsBadStaleSweepField(t *testing.T) {
	c := Default()
	c.StaleSweepInterval = 100 * time.Millisecond
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "CONSOLE_STALE_SWEEP_INTERVAL") {
		t.Fatalf("Validate = %v", err)
	}
}
