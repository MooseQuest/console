package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultCheckRetentionDays is how long check history is kept when
	// CONSOLE_CHECK_RETENTION_DAYS is unset.
	DefaultCheckRetentionDays = 30
	// MaxCheckRetentionDays bounds CONSOLE_CHECK_RETENTION_DAYS (about 100
	// years) so the day count can never overflow a time.Duration.
	MaxCheckRetentionDays = 36500
	// MaxCheckRowsPerComponent bounds CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT.
	MaxCheckRowsPerComponent = 100_000_000
)

// CheckRetention returns the check history retention window, or 0 when checks
// are kept forever (CheckRetentionDays == 0).
func (c Config) CheckRetention() time.Duration {
	return time.Duration(c.CheckRetentionDays) * 24 * time.Hour
}

// ParseCheckRetentionDays parses a CONSOLE_CHECK_RETENTION_DAYS value. Empty
// yields the default (30); "0" keeps checks forever. Anything non-numeric,
// negative or above MaxCheckRetentionDays is an error naming the variable.
func ParseCheckRetentionDays(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultCheckRetentionDays, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid CONSOLE_CHECK_RETENTION_DAYS %q: must be a whole number of days (0 keeps check history forever)", raw)
	}
	if n < 0 || n > MaxCheckRetentionDays {
		return 0, fmt.Errorf("invalid CONSOLE_CHECK_RETENTION_DAYS %q: must be between 0 and %d (0 keeps check history forever)", raw, MaxCheckRetentionDays)
	}
	return n, nil
}

// ParseCheckMaxRows parses a CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT value.
// Empty or "0" means no per-component cap.
func ParseCheckMaxRows(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > MaxCheckRowsPerComponent {
		return 0, fmt.Errorf("invalid CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT %q: must be a whole number between 0 and %d (0 means no cap)", raw, MaxCheckRowsPerComponent)
	}
	return n, nil
}

// loadCheckRetention fills the check retention fields from the environment. A
// bad value is kept in c.checkRetentionErr and surfaced by Validate so FromEnv
// keeps its signature.
func (c *Config) loadCheckRetention() {
	n, err := ParseCheckRetentionDays(os.Getenv("CONSOLE_CHECK_RETENTION_DAYS"))
	if err != nil {
		c.checkRetentionErr = err
		return
	}
	c.CheckRetentionDays = n
	m, err := ParseCheckMaxRows(os.Getenv("CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT"))
	if err != nil {
		c.checkRetentionErr = err
		return
	}
	c.CheckMaxRowsPerComponent = m
}

func (c Config) validateCheckRetention() error {
	if c.checkRetentionErr != nil {
		return c.checkRetentionErr
	}
	if c.CheckRetentionDays < 0 || c.CheckRetentionDays > MaxCheckRetentionDays {
		return fmt.Errorf("invalid check retention %d days: must be between 0 and %d", c.CheckRetentionDays, MaxCheckRetentionDays)
	}
	if c.CheckMaxRowsPerComponent < 0 || c.CheckMaxRowsPerComponent > MaxCheckRowsPerComponent {
		return fmt.Errorf("invalid check row cap %d: must be between 0 and %d", c.CheckMaxRowsPerComponent, MaxCheckRowsPerComponent)
	}
	return nil
}
