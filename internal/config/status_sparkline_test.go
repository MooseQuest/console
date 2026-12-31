package config

import (
	"strings"
	"testing"
)

func TestStatusSparklinePointsFromEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		want    int
		wantErr bool
	}{
		{"unset", "", 60, false},
		{"blank", "  ", 60, false},
		{"zero disables", "0", 0, false},
		{"off disables", "off", 0, false},
		{"OFF disables", " OFF ", 0, false},
		{"override", "120", 120, false},
		{"minimum", "10", 10, false},
		{"maximum", "240", 240, false},
		{"below minimum", "5", 0, true},
		{"above maximum", "241", 0, true},
		{"not a number", "abc", 0, true},
		{"fraction", "60.5", 0, true},
		{"negative", "-1", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CONSOLE_STATUS_SPARKLINE_POINTS", tc.env)
			c := FromEnv()
			err := c.Validate()
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "CONSOLE_STATUS_SPARKLINE_POINTS") {
					t.Fatalf("Validate = %v, want an error naming the variable", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.StatusSparklinePoints != tc.want {
				t.Fatalf("StatusSparklinePoints = %d, want %d", c.StatusSparklinePoints, tc.want)
			}
		})
	}
}

func TestStatusSparklinePointsDefault(t *testing.T) {
	if got := Default().StatusSparklinePoints; got != 60 {
		t.Fatalf("default = %d", got)
	}
}

func TestValidateRejectsBadStatusSparklinePointsField(t *testing.T) {
	c := Default()
	c.StatusSparklinePoints = 5
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "CONSOLE_STATUS_SPARKLINE_POINTS") {
		t.Fatalf("Validate = %v", err)
	}
	c.StatusSparklinePoints = 0
	if err := c.Validate(); err != nil {
		t.Fatalf("0 must be valid: %v", err)
	}
}
