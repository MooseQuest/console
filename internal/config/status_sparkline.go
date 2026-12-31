package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	// DefaultStatusSparklinePoints is how many recent checks each Status page
	// sparkline plots.
	DefaultStatusSparklinePoints = 60
	// MinStatusSparklinePoints and MaxStatusSparklinePoints bound a nonzero
	// CONSOLE_STATUS_SPARKLINE_POINTS. The ceiling keeps each history read well
	// under the 1000-row cap of GET /api/components/{key}/checks.
	MinStatusSparklinePoints = 10
	MaxStatusSparklinePoints = 240
)

// ParseStatusSparklinePoints parses a CONSOLE_STATUS_SPARKLINE_POINTS value. An
// empty (or all-blank) value yields the default; "0" and "off" turn the
// sparklines off. Anything else must be a whole number between
// MinStatusSparklinePoints and MaxStatusSparklinePoints, or the error names the
// variable.
func ParseStatusSparklinePoints(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultStatusSparklinePoints, nil
	}
	if strings.EqualFold(raw, "off") {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid CONSOLE_STATUS_SPARKLINE_POINTS %q: must be a whole number such as 60 (0 or off turns sparklines off)", raw)
	}
	if err := checkStatusSparklinePoints(n); err != nil {
		return 0, fmt.Errorf("invalid CONSOLE_STATUS_SPARKLINE_POINTS %q: %w", raw, err)
	}
	return n, nil
}

func checkStatusSparklinePoints(n int) error {
	if n != 0 && (n < MinStatusSparklinePoints || n > MaxStatusSparklinePoints) {
		return fmt.Errorf("must be 0 or off, or between %d and %d", MinStatusSparklinePoints, MaxStatusSparklinePoints)
	}
	return nil
}

// loadStatusSparklinePoints fills StatusSparklinePoints from the environment. A
// bad value is kept in c.sparklineErr and surfaced by Validate so FromEnv keeps
// its signature.
func (c *Config) loadStatusSparklinePoints() {
	n, err := ParseStatusSparklinePoints(os.Getenv("CONSOLE_STATUS_SPARKLINE_POINTS"))
	if err != nil {
		c.sparklineErr = err
		return
	}
	c.StatusSparklinePoints = n
}

func (c Config) validateStatusSparklinePoints() error {
	if c.sparklineErr != nil {
		return c.sparklineErr
	}
	if err := checkStatusSparklinePoints(c.StatusSparklinePoints); err != nil {
		return fmt.Errorf("invalid CONSOLE_STATUS_SPARKLINE_POINTS %d: %w", c.StatusSparklinePoints, err)
	}
	return nil
}
