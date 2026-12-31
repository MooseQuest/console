package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	// DefaultStatusRefresh is how often the Status page polls for new data.
	DefaultStatusRefresh = 30 * time.Second
	// MinStatusRefresh and MaxStatusRefresh bound a nonzero
	// CONSOLE_STATUS_REFRESH. The floor matches the fragment cache window, so a
	// faster poll could never see newer data.
	MinStatusRefresh = 5 * time.Second
	MaxStatusRefresh = time.Hour
)

// ParseStatusRefresh parses a CONSOLE_STATUS_REFRESH value, a Go duration. An
// empty (or all-blank) value yields the default; "0" and "off" turn the Status
// page's auto-refresh off. Anything else must be between MinStatusRefresh and
// MaxStatusRefresh, or the error names the variable.
func ParseStatusRefresh(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultStatusRefresh, nil
	}
	if strings.EqualFold(raw, "off") {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid CONSOLE_STATUS_REFRESH %q: must be a duration such as 30s (0 or off turns auto-refresh off)", raw)
	}
	if err := checkStatusRefresh(d); err != nil {
		return 0, fmt.Errorf("invalid CONSOLE_STATUS_REFRESH %q: %w", raw, err)
	}
	return d, nil
}

func checkStatusRefresh(d time.Duration) error {
	if d != 0 && (d < MinStatusRefresh || d > MaxStatusRefresh) {
		return fmt.Errorf("must be 0 or off, or between %s and %s", MinStatusRefresh, MaxStatusRefresh)
	}
	return nil
}

// loadStatusRefresh fills StatusRefresh from the environment. A bad value is
// kept in c.statusRefreshErr and surfaced by Validate so FromEnv keeps its
// signature.
func (c *Config) loadStatusRefresh() {
	d, err := ParseStatusRefresh(os.Getenv("CONSOLE_STATUS_REFRESH"))
	if err != nil {
		c.statusRefreshErr = err
		return
	}
	c.StatusRefresh = d
}

func (c Config) validateStatusRefresh() error {
	if c.statusRefreshErr != nil {
		return c.statusRefreshErr
	}
	if err := checkStatusRefresh(c.StatusRefresh); err != nil {
		return fmt.Errorf("invalid CONSOLE_STATUS_REFRESH %s: %w", c.StatusRefresh, err)
	}
	return nil
}
