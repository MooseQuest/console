package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	// DefaultStaleSweepInterval is how often `serve` checks push components for
	// staleness when CONSOLE_STALE_SWEEP_INTERVAL is unset.
	DefaultStaleSweepInterval = 30 * time.Second
	// MinStaleSweepInterval and MaxStaleSweepInterval bound a nonzero
	// CONSOLE_STALE_SWEEP_INTERVAL.
	MinStaleSweepInterval = time.Second
	MaxStaleSweepInterval = 24 * time.Hour
)

// ParseStaleSweepInterval parses a CONSOLE_STALE_SWEEP_INTERVAL value, a Go
// duration. An empty (or all-blank) value yields the default; "0" turns the
// sweeper off. Anything else must be between MinStaleSweepInterval and
// MaxStaleSweepInterval, or the error names the variable.
func ParseStaleSweepInterval(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultStaleSweepInterval, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid CONSOLE_STALE_SWEEP_INTERVAL %q: must be a duration such as 30s (0 turns the sweeper off)", raw)
	}
	if err := checkStaleSweepInterval(d); err != nil {
		return 0, fmt.Errorf("invalid CONSOLE_STALE_SWEEP_INTERVAL %q: %w", raw, err)
	}
	return d, nil
}

func checkStaleSweepInterval(d time.Duration) error {
	if d != 0 && (d < MinStaleSweepInterval || d > MaxStaleSweepInterval) {
		return fmt.Errorf("must be 0 (off) or between %s and %s", MinStaleSweepInterval, MaxStaleSweepInterval)
	}
	return nil
}

// loadStaleSweep fills StaleSweepInterval from the environment. A bad value is
// kept in c.staleSweepErr and surfaced by Validate so FromEnv keeps its
// signature.
func (c *Config) loadStaleSweep() {
	d, err := ParseStaleSweepInterval(os.Getenv("CONSOLE_STALE_SWEEP_INTERVAL"))
	if err != nil {
		c.staleSweepErr = err
		return
	}
	c.StaleSweepInterval = d
}

func (c Config) validateStaleSweep() error {
	if c.staleSweepErr != nil {
		return c.staleSweepErr
	}
	if err := checkStaleSweepInterval(c.StaleSweepInterval); err != nil {
		return fmt.Errorf("invalid CONSOLE_STALE_SWEEP_INTERVAL %s: %w", c.StaleSweepInterval, err)
	}
	return nil
}
