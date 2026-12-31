package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	// DefaultSessionRetentionDays is how long per-session rows are kept when
	// CONSOLE_SESSION_RETENTION_DAYS is unset.
	DefaultSessionRetentionDays = 30
	// DefaultSessionRollupRetentionDays is how long daily rollups are kept when
	// CONSOLE_SESSION_ROLLUP_RETENTION_DAYS is unset.
	DefaultSessionRollupRetentionDays = 365
	// MaxSessionRetentionDays bounds both windows (about 100 years).
	MaxSessionRetentionDays = 36500
)

// EffectiveSessionRetentionDays is the per-session retention window in whole
// days. A Config built by hand has 0, which means the default; FromEnv never
// yields 0 because 0 is rejected.
func (c Config) EffectiveSessionRetentionDays() int {
	if c.SessionRetentionDays <= 0 {
		return DefaultSessionRetentionDays
	}
	return c.SessionRetentionDays
}

// EffectiveSessionRollupRetentionDays is the rollup window in whole days, with
// the same default rule as EffectiveSessionRetentionDays.
func (c Config) EffectiveSessionRollupRetentionDays() int {
	if c.SessionRollupRetentionDays <= 0 {
		return DefaultSessionRollupRetentionDays
	}
	return c.SessionRollupRetentionDays
}

// parseSessionDays parses one whole-day window. Empty yields def; 0, a
// negative number, text and anything above MaxSessionRetentionDays are errors
// naming the variable.
func parseSessionDays(name, raw string, def int) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > MaxSessionRetentionDays {
		return 0, fmt.Errorf("invalid %s %q: must be a whole number of days between 1 and %d (0 is not allowed: sessions are summarized into daily rollups before they are deleted)", name, raw, MaxSessionRetentionDays)
	}
	return n, nil
}

// ParseSessionRetentionDays parses a CONSOLE_SESSION_RETENTION_DAYS value.
func ParseSessionRetentionDays(raw string) (int, error) {
	return parseSessionDays("CONSOLE_SESSION_RETENTION_DAYS", raw, DefaultSessionRetentionDays)
}

// ParseSessionRollupRetentionDays parses a CONSOLE_SESSION_ROLLUP_RETENTION_DAYS value.
func ParseSessionRollupRetentionDays(raw string) (int, error) {
	return parseSessionDays("CONSOLE_SESSION_ROLLUP_RETENTION_DAYS", raw, DefaultSessionRollupRetentionDays)
}

// loadSessionRetention fills the session retention fields from the
// environment. A bad value is kept in c.sessionRetentionErr and surfaced by
// Validate so FromEnv keeps its signature.
func (c *Config) loadSessionRetention() {
	n, err := ParseSessionRetentionDays(os.Getenv("CONSOLE_SESSION_RETENTION_DAYS"))
	if err != nil {
		c.sessionRetentionErr = err
		return
	}
	c.SessionRetentionDays = n
	m, err := ParseSessionRollupRetentionDays(os.Getenv("CONSOLE_SESSION_ROLLUP_RETENTION_DAYS"))
	if err != nil {
		c.sessionRetentionErr = err
		return
	}
	c.SessionRollupRetentionDays = m
}

func (c Config) validateSessionRetention() error {
	if c.sessionRetentionErr != nil {
		return c.sessionRetentionErr
	}
	if c.SessionRetentionDays < 0 || c.SessionRetentionDays > MaxSessionRetentionDays {
		return fmt.Errorf("invalid session retention %d days: must be between 1 and %d", c.SessionRetentionDays, MaxSessionRetentionDays)
	}
	if c.SessionRollupRetentionDays < 0 || c.SessionRollupRetentionDays > MaxSessionRetentionDays {
		return fmt.Errorf("invalid session rollup retention %d days: must be between 1 and %d", c.SessionRollupRetentionDays, MaxSessionRetentionDays)
	}
	if s, r := c.EffectiveSessionRetentionDays(), c.EffectiveSessionRollupRetentionDays(); r < s {
		return fmt.Errorf("invalid CONSOLE_SESSION_ROLLUP_RETENTION_DAYS %d: must be at least CONSOLE_SESSION_RETENTION_DAYS (%d), or rollups would be deleted before the sessions they summarize", r, s)
	}
	return nil
}
