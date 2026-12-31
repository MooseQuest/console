package config

import (
	"strings"
	"testing"
	"time"
)

func TestStatusRefreshFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		want    time.Duration
		wantErr bool
	}{
		{"unset", "", 30 * time.Second, false},
		{"blank", "  ", 30 * time.Second, false},
		{"zero disables", "0", 0, false},
		{"zero with unit", "0s", 0, false},
		{"off disables", "off", 0, false},
		{"OFF disables", " OFF ", 0, false},
		{"override", "45s", 45 * time.Second, false},
		{"minimum", "5s", 5 * time.Second, false},
		{"maximum", "1h", time.Hour, false},
		{"below minimum", "2s", 0, true},
		{"above maximum", "2h", 0, true},
		{"not a duration", "abc", 0, true},
		{"bare number", "30", 0, true},
		{"negative", "-5s", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CONSOLE_STATUS_REFRESH", tc.env)
			c := FromEnv()
			err := c.Validate()
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "CONSOLE_STATUS_REFRESH") {
					t.Fatalf("Validate = %v, want an error naming the variable", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.StatusRefresh != tc.want {
				t.Fatalf("StatusRefresh = %s, want %s", c.StatusRefresh, tc.want)
			}
		})
	}
}

func TestStatusRefreshDefault(t *testing.T) {
	if got := Default().StatusRefresh; got != 30*time.Second {
		t.Fatalf("default = %s", got)
	}
}

func TestValidateRejectsBadStatusRefreshField(t *testing.T) {
	c := Default()
	c.StatusRefresh = time.Second
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "CONSOLE_STATUS_REFRESH") {
		t.Fatalf("Validate = %v", err)
	}
}
