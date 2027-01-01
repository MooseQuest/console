// Package config holds Console's runtime configuration. Configuration is read
// from environment variables with sensible defaults; the CLI layers flags on
// top. Keeping this dependency-free (env + defaults, no YAML parser) keeps the
// binary small and the config surface obvious.
package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// Config is the resolved runtime configuration.
type Config struct {
	// Addr is the HTTP listen address. Defaults to loopback (127.0.0.1:8080)
	// because the API and dashboard have no built-in authentication yet —
	// exposing them requires an authenticating reverse proxy. Set ":8080" (all
	// interfaces) deliberately, behind such a proxy. See docs/security/.
	Addr string
	// DB is the storage DSN. For SQLite this is a file path ("console.db") or
	// "" / ":memory:" for an in-memory database.
	DB string
	// StorePlugin is the path to an out-of-process storage-backend plugin
	// executable (e.g. console-plugin-postgres). When set, it replaces the
	// built-in SQLite store; the plugin inherits this process's environment.
	StorePlugin string
	// NotifyPlugins are paths to out-of-process notifier plugin executables
	// (e.g. console-plugin-slack). Each is launched and registered as a sink;
	// plugins inherit this process's environment (e.g. CONSOLE_SLACK_WEBHOOK_URL).
	NotifyPlugins []string
	// StatusPlugins are paths to out-of-process status-provider plugin
	// executables (e.g. console-plugin-cloudflare). Each is launched and
	// registered with the status engine; plugins inherit this process's
	// environment (e.g. CLOUDFLARE_API_TOKEN).
	StatusPlugins []string
	// LLMPlugin is the path to an out-of-process LLM provider plugin executable
	// (e.g. console-plugin-anthropic). When set, it supplies the AI-Assisted
	// onboarding provider over gRPC; empty disables AI-Assisted mode. The plugin
	// inherits this process's environment (e.g. ANTHROPIC_API_KEY).
	LLMPlugin string
	// Metrics enables in-process metrics collection (internal/obs). When false
	// the App uses the allocation-free no-op Recorder. Defaults to true.
	Metrics bool
	// MetricsAddr, when set, serves /metrics on a separate listener at this
	// address instead of the main one (CONSOLE_METRICS_ADDR).
	MetricsAddr string
	// LogFormat selects the log encoding: "text" (default) or "json"
	// (CONSOLE_LOG_FORMAT). Check with Validate.
	LogFormat string
	// Version is the build version reported by console_build_info. It is set
	// by the caller (not read from the environment); empty becomes "unknown".
	Version string
	// AuthMode is CONSOLE_AUTH: "auto" (default) or "disabled". Check with Validate.
	AuthMode string
	// Tokens are the static API tokens (CONSOLE_{ADMIN,WRITE,READ,EVAL}_TOKENS
	// and _FILE variants). Secret; renders as counts only.
	Tokens Tokens
	// CookieSecure is CONSOLE_COOKIE_SECURE: "auto" (default) or "always".
	// Check with Validate.
	CookieSecure string

	// ClientIPHeader is CONSOLE_CLIENT_IP_HEADER: when set, the login throttle
	// keys on this request header (set by a trusted reverse proxy) instead of
	// the TCP peer address. Empty (default) ignores all forwarded headers.
	ClientIPHeader string
	// TrustedOrigins is CONSOLE_TRUSTED_ORIGINS: extra origins (scheme://host
	// [:port]) whose browser POSTs pass the cross-origin check, for proxies
	// that rewrite Host. With no authenticator on a loopback bind, their hosts
	// are also accepted as the Host header (see internal/server/openguard.go).
	TrustedOrigins []string
	// AuditRetentionDays is CONSOLE_AUDIT_RETENTION_DAYS: how many days of
	// key-management audit events `serve` keeps. 0 keeps them forever. Defaults
	// to DefaultAuditRetentionDays.
	AuditRetentionDays int
	// CheckRetentionDays is CONSOLE_CHECK_RETENTION_DAYS: how many days of
	// check history `serve` keeps (each component's latest check is always
	// kept). 0 keeps history forever. Defaults to DefaultCheckRetentionDays.
	CheckRetentionDays int
	// CheckMaxRowsPerComponent is CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT: when
	// above 0, `serve` also trims each component to its newest N checks.
	CheckMaxRowsPerComponent int
	// SessionRetentionDays is CONSOLE_SESSION_RETENTION_DAYS: how many whole
	// days of per-session rows `serve` keeps (default 30, 1 to 36500; 0 is
	// rejected because sessions are rolled up before they are deleted). A
	// Config built by hand has 0, read as the default through
	// EffectiveSessionRetentionDays.
	SessionRetentionDays int
	// SessionRollupRetentionDays is CONSOLE_SESSION_ROLLUP_RETENTION_DAYS: how
	// many days of daily rollups to keep (default 365, 1 to 36500, at least
	// SessionRetentionDays).
	SessionRollupRetentionDays int
	// StaleSweepInterval is CONSOLE_STALE_SWEEP_INTERVAL: how often `serve`
	// checks push components for staleness and notifies. It is also the startup
	// grace period. 0 turns the sweeper off (run it on exactly one replica).
	// Defaults to DefaultStaleSweepInterval.
	StaleSweepInterval time.Duration
	// IngestMaxBatch is CONSOLE_INGEST_MAX_BATCH: the most records one
	// POST /api/ingest accepts. Defaults to DefaultIngestMaxBatch and is clamped
	// to 1..1000. Read it through EffectiveIngestMaxBatch.
	IngestMaxBatch int
	// StatusRefresh is CONSOLE_STATUS_REFRESH: how often the Status page polls
	// for new data. 0 turns auto-refresh off (also "off"). Defaults to
	// DefaultStatusRefresh. A Config built by hand has 0, so refresh is off
	// unless it is set.
	StatusRefresh time.Duration
	// StatusSparklinePoints is CONSOLE_STATUS_SPARKLINE_POINTS: how many recent
	// checks each Status page sparkline plots. 0 turns sparklines off (also
	// "off"); otherwise 10 to 240. Defaults to DefaultStatusSparklinePoints. A
	// Config built by hand has 0, so sparklines are off unless it is set.
	StatusSparklinePoints int
	// AttentionNotify is CONSOLE_ATTENTION_NOTIFY: when true, the derived
	// per-machine attention components notify like any other component. Off by
	// default: derived checks emit nothing and the stale sweeper skips them.
	AttentionNotify bool

	sparklineErr        error // CONSOLE_STATUS_SPARKLINE_POINTS error from FromEnv, reported by Validate
	statusRefreshErr    error // CONSOLE_STATUS_REFRESH error from FromEnv, reported by Validate
	staleSweepErr       error // CONSOLE_STALE_SWEEP_INTERVAL error from FromEnv, reported by Validate
	ingestErr           error // CONSOLE_INGEST_MAX_BATCH error from FromEnv, reported by Validate
	authErr             error // token-source error from FromEnv, reported by Validate
	sessionRetentionErr error // CONSOLE_SESSION_* retention error from FromEnv, reported by Validate
	checkRetentionErr   error // CONSOLE_CHECK_* retention error from FromEnv, reported by Validate
	retentionErr        error // CONSOLE_AUDIT_RETENTION_DAYS error from FromEnv, reported by Validate
}

// Log formats accepted by Config.LogFormat.
const (
	LogText = "text"
	LogJSON = "json"
)

// Validate reports a configuration error, e.g. an unknown CONSOLE_LOG_FORMAT.
func (c Config) Validate() error {
	if err := c.validateAuth(); err != nil {
		return err
	}
	if c.retentionErr != nil {
		return c.retentionErr
	}
	if c.ingestErr != nil {
		return c.ingestErr
	}
	if err := c.validateCheckRetention(); err != nil {
		return err
	}
	if err := c.validateSessionRetention(); err != nil {
		return err
	}
	if c.AuditRetentionDays < 0 || c.AuditRetentionDays > MaxAuditRetentionDays {
		return fmt.Errorf("invalid audit retention %d days: must be between 0 and %d", c.AuditRetentionDays, MaxAuditRetentionDays)
	}
	if err := c.validateStaleSweep(); err != nil {
		return err
	}
	if err := c.validateStatusRefresh(); err != nil {
		return err
	}
	if err := c.validateStatusSparklinePoints(); err != nil {
		return err
	}
	switch c.LogFormat {
	case LogText, LogJSON:
		return nil
	}
	return fmt.Errorf("invalid CONSOLE_LOG_FORMAT %q: allowed values are %q or %q", c.LogFormat, LogText, LogJSON)
}

// Default returns the baseline configuration before env/flag overrides.
func Default() Config {
	return Config{
		Addr: "127.0.0.1:8080",
		DB:   "console.db",

		Metrics:   true,
		LogFormat: LogText,
		AuthMode:  AuthAuto,

		CookieSecure: CookieSecureAuto,

		AuditRetentionDays:         DefaultAuditRetentionDays,
		IngestMaxBatch:             DefaultIngestMaxBatch,
		CheckRetentionDays:         DefaultCheckRetentionDays,
		SessionRetentionDays:       DefaultSessionRetentionDays,
		SessionRollupRetentionDays: DefaultSessionRollupRetentionDays,
		StaleSweepInterval:         DefaultStaleSweepInterval,
		StatusRefresh:              DefaultStatusRefresh,

		StatusSparklinePoints: DefaultStatusSparklinePoints,
	}
}

// FromEnv returns the default config with any CONSOLE_* environment overrides
// applied. Recognized variables:
//
//	CONSOLE_ADDR          HTTP listen address (default "127.0.0.1:8080", loopback)
//	CONSOLE_DB            storage DSN / SQLite path (default "console.db")
//	CONSOLE_STORE_PLUGIN   path to an out-of-process storage-backend plugin
//	CONSOLE_NOTIFY_PLUGINS comma/space-separated notifier plugin paths
//	CONSOLE_STATUS_PLUGINS comma/space-separated status-provider plugin paths
//	CONSOLE_LLM_PLUGIN     path to an out-of-process LLM provider plugin
//	CONSOLE_METRICS        "off"/"false"/"0"/"no" disables metrics (default on)
//	CONSOLE_METRICS_ADDR   serve /metrics on this separate address (default: main listener)
//	CONSOLE_LOG_FORMAT     "text" (default) or "json"; anything else fails Validate
//	CONSOLE_AUTH           "auto" (default) or "disabled"; anything else fails Validate
//	CONSOLE_COOKIE_SECURE  session cookie Secure flag: "auto" (default) or "always"
//	CONSOLE_CLIENT_IP_HEADER  header a trusted proxy sets to the client IP (e.g.
//	                       "X-Forwarded-For"); the login throttle keys on it. Default: off
//	CONSOLE_TRUSTED_ORIGINS  comma-separated origins (https://console.example.com)
//	                       allowed through the cross-origin check behind a Host-rewriting proxy
//	CONSOLE_AUDIT_RETENTION_DAYS  days of key audit events to keep: unset = 90,
//	                       0 = forever; negative or non-numeric fails Validate
//	CONSOLE_CHECK_RETENTION_DAYS  days of check history to keep: unset = 30,
//	                       0 = forever (no pruning); each component's latest check is always kept
//	CONSOLE_CHECK_MAX_ROWS_PER_COMPONENT  optional cap of newest checks kept per
//	                       component: unset or 0 = no cap
//	CONSOLE_INGEST_MAX_BATCH  most records per POST /api/ingest: unset = 100,
//	                       clamped to 1..1000; non-numeric fails Validate
//	CONSOLE_STALE_SWEEP_INTERVAL  how often serve checks push components for
//	                       staleness: unset = 30s, 0 = off, else 1s to 24h
//	CONSOLE_STATUS_REFRESH  how often the Status page refreshes itself: unset =
//	                       30s, 0 or off = no auto-refresh, else 5s to 1h
//	CONSOLE_STATUS_SPARKLINE_POINTS  checks plotted per Status page sparkline:
//	                       unset = 60, 0 or off = no sparklines, else 10 to 240
//	CONSOLE_ATTENTION_NOTIFY  "true" lets the derived claude.<machine>.attention
//	                       components notify and be swept for staleness: default off
//	CONSOLE_{ADMIN,WRITE,READ,EVAL}_TOKENS  comma-separated API tokens per scope
//	CONSOLE_{...}_TOKENS_FILE  same, one token per line (blank lines and # comments
//	                       ignored); setting both NAME and NAME_FILE is an error
//
// Provider-specific variables (e.g. ANTHROPIC_API_KEY, CLOUDFLARE_API_TOKEN,
// CONSOLE_SLACK_WEBHOOK_URL, CONSOLE_MODEL) are read by the relevant plugin,
// which inherits this process's environment — the host does not consume them.
func FromEnv() Config {
	c := Default()
	if v := os.Getenv("CONSOLE_ADDR"); v != "" {
		c.Addr = v
	}
	if v, ok := os.LookupEnv("CONSOLE_DB"); ok {
		c.DB = v
	}
	c.StorePlugin = os.Getenv("CONSOLE_STORE_PLUGIN")
	c.NotifyPlugins = splitList(os.Getenv("CONSOLE_NOTIFY_PLUGINS"))
	c.StatusPlugins = splitList(os.Getenv("CONSOLE_STATUS_PLUGINS"))
	c.LLMPlugin = os.Getenv("CONSOLE_LLM_PLUGIN")
	c.MetricsAddr = strings.TrimSpace(os.Getenv("CONSOLE_METRICS_ADDR"))
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("CONSOLE_LOG_FORMAT"))); v != "" {
		c.LogFormat = v
	}
	c.loadAuth()
	c.loadRetention()
	c.loadIngest()
	c.loadCheckRetention()
	c.loadSessionRetention()
	c.loadStaleSweep()
	c.loadStatusRefresh()
	c.loadStatusSparklinePoints()
	c.loadAttention()
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CONSOLE_METRICS"))) {
	case "off", "false", "0", "no":
		c.Metrics = false
	}
	return c
}

// splitList splits a comma- or space-separated list, trimming blanks.
func splitList(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}
