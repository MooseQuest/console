package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	// DefaultIngestMaxBatch is the most records one POST /api/ingest accepts
	// when CONSOLE_INGEST_MAX_BATCH is unset.
	DefaultIngestMaxBatch = 100
	// MinIngestMaxBatch and MaxIngestMaxBatch clamp CONSOLE_INGEST_MAX_BATCH.
	MinIngestMaxBatch = 1
	MaxIngestMaxBatch = 1000
)

// ParseIngestMaxBatch parses a CONSOLE_INGEST_MAX_BATCH value. An empty (or
// all-blank) value yields the default. A whole number outside 1..1000 is
// clamped into that range. Anything non-numeric is an error naming the
// variable.
func ParseIngestMaxBatch(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultIngestMaxBatch, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid CONSOLE_INGEST_MAX_BATCH %q: must be a whole number between %d and %d", raw, MinIngestMaxBatch, MaxIngestMaxBatch)
	}
	return clampIngestMaxBatch(n), nil
}

func clampIngestMaxBatch(n int) int {
	return min(max(n, MinIngestMaxBatch), MaxIngestMaxBatch)
}

// EffectiveIngestMaxBatch returns IngestMaxBatch clamped to 1..1000, with the
// default for an unset (zero) value, so a hand-built Config is always usable.
func (c Config) EffectiveIngestMaxBatch() int {
	if c.IngestMaxBatch == 0 {
		return DefaultIngestMaxBatch
	}
	return clampIngestMaxBatch(c.IngestMaxBatch)
}

// loadIngest fills IngestMaxBatch from the environment. A bad value is kept in
// c.ingestErr and surfaced by Validate so FromEnv keeps its signature.
func (c *Config) loadIngest() {
	n, err := ParseIngestMaxBatch(os.Getenv("CONSOLE_INGEST_MAX_BATCH"))
	if err != nil {
		c.ingestErr = err
		return
	}
	c.IngestMaxBatch = n
}
