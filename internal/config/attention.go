package config

import (
	"os"
	"strings"
)

// loadAttention reads CONSOLE_ATTENTION_NOTIFY. Only an explicit true value
// turns it on; anything else (unset, blank, false, junk) leaves it off, so a
// typo never turns notifications on.
func (c *Config) loadAttention() {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CONSOLE_ATTENTION_NOTIFY"))) {
	case "true", "1", "yes", "on":
		c.AttentionNotify = true
	}
}
