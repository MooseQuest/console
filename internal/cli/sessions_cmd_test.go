package cli

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
)

var sessionsNow = time.Date(2026, 6, 20, 9, 0, 0, 0, time.UTC)

// sessionsDB seeds a file database with sessions on three days: one 45 days
// back and one 35 days back (both with an old updated_at), and one a day ago.
func sessionsDB(t *testing.T, cfg config.Config) config.Config {
	t.Helper()
	ctx := context.Background()
	cfg.DB = filepath.Join(t.TempDir(), "s.db")
	a, err := app.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cost := 2.0
	tok := int64(10)
	for _, s := range []struct {
		id   string
		days int
	}{{"old45", 45}, {"old35", 35}, {"recent", 1}} {
		in := core.AgentSession{Machine: "machine-a", SessionID: s.id, State: core.SessionStopped,
			LastEventAt: sessionsNow.AddDate(0, 0, -s.days), CostSource: "api",
			Usage: core.SessionUsage{CostUSDEst: &cost, TokensIn: &tok}}
		if _, err := a.Sessions.UpsertSession(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	a.Close()
	raw, err := sql.Open("sqlite", cfg.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE agent_sessions SET updated_at = '2026-04-01T00:00:00.000000000Z' WHERE session_id IN ('old45', 'old35')`); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func openCfg(cfg config.Config) func() (*app.App, error) {
	return func() (*app.App, error) { return app.New(context.Background(), cfg) }
}

func runSessionsPrune(cfg config.Config, args ...string) (string, error) {
	var out bytes.Buffer
	err := sessionsPrune(context.Background(), args, &out, openCfg(cfg), func() time.Time { return sessionsNow }, time.UTC)
	return out.String(), err
}

func sessionRows(t *testing.T, cfg config.Config) (sessions, rollups int) {
	t.Helper()
	raw, err := sql.Open("sqlite", cfg.DB)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := raw.QueryRow(`SELECT COUNT(*) FROM agent_sessions`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRow(`SELECT COUNT(*) FROM agent_session_daily`).Scan(&rollups); err != nil {
		t.Fatal(err)
	}
	return
}

func TestSessionsPruneUsesConfiguredRetention(t *testing.T) {
	cfg := sessionsDB(t, config.Config{SessionRetentionDays: 40})
	out, err := runSessionsPrune(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// 40 days keeps old35 and recent; only old45 goes.
	if !strings.Contains(out, "deleted 1 session row(s)") {
		t.Errorf("out = %q", out)
	}
	if s, r := sessionRows(t, cfg); s != 2 || r != 3 {
		t.Fatalf("sessions=%d rollups=%d, want 2 and 3 (one rollup per day with sessions)", s, r)
	}
}

func TestSessionsPruneDefaultsToThirtyDays(t *testing.T) {
	cfg := sessionsDB(t, config.Config{}) // hand-built config: the default window
	if _, err := runSessionsPrune(cfg); err != nil {
		t.Fatal(err)
	}
	if s, _ := sessionRows(t, cfg); s != 1 {
		t.Fatalf("left %d sessions, want 1 (30-day default)", s)
	}
}

func TestSessionsPruneOlderThanOverrides(t *testing.T) {
	cfg := sessionsDB(t, config.Config{SessionRetentionDays: 30})
	if _, err := runSessionsPrune(cfg, "--older-than", "40d"); err != nil {
		t.Fatal(err)
	}
	if s, _ := sessionRows(t, cfg); s != 2 {
		t.Fatalf("--older-than 40d left %d sessions, want 2", s)
	}
}

func TestSessionsPruneDryRunWritesNothing(t *testing.T) {
	cfg := sessionsDB(t, config.Config{SessionRetentionDays: 30})
	out, err := runSessionsPrune(cfg, "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Dry run: 3 day(s) would be rolled up, 2 session row(s) would be deleted") || !strings.Contains(out, "Nothing was written") {
		t.Errorf("out = %q", out)
	}
	if s, r := sessionRows(t, cfg); s != 3 || r != 0 {
		t.Fatalf("dry run left sessions=%d rollups=%d, want 3 and 0 (not even rollups)", s, r)
	}
}

func TestSessionsPruneRejectsBadArguments(t *testing.T) {
	for _, args := range [][]string{
		{"--older-than", "0"},
		{"--older-than", "0d"},
		{"--older-than", "-5d"},
		{"--older-than", "36h"},
		{"--older-than", "12h"},
		{"--older-than", "soon"},
		{"--older-than", "36501d"},
		{"extra"},
		{"--bogus"},
	} {
		opened := false
		var out bytes.Buffer
		err := sessionsPrune(context.Background(), args, &out, func() (*app.App, error) {
			opened = true
			return nil, errors.New("must not open")
		}, func() time.Time { return sessionsNow }, time.UTC)
		var ue *usageError
		if err == nil || !errors.As(err, &ue) {
			t.Errorf("%v: err = %v, want a usage error", args, err)
		}
		if opened {
			t.Errorf("%v: opened the store before validating", args)
		}
	}
}

func TestSessionsUnsupportedBackend(t *testing.T) {
	open := func() (*app.App, error) { return &app.App{Config: config.Default()}, nil } // SessionRetention nil
	var out bytes.Buffer
	now := func() time.Time { return sessionsNow }
	for name, fn := range map[string]func() error{
		"prune":  func() error { return sessionsPrune(context.Background(), nil, &out, open, now, time.UTC) },
		"rollup": func() error { return sessionsRollup(context.Background(), nil, &out, open, now, time.UTC) },
	} {
		err := fn()
		if err == nil || err.Error() != "sessions retention is not available on this storage backend" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if out.Len() != 0 {
		t.Errorf("printed %q", out.String())
	}
}

func TestSessionsRollupDay(t *testing.T) {
	cfg := sessionsDB(t, config.Config{SessionRetentionDays: 30})
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := sessionsRollup(context.Background(), args, &out, openCfg(cfg), func() time.Time { return sessionsNow }, time.UTC)
		return out.String(), err
	}
	out, err := run()
	if err != nil || !strings.Contains(out, "Rolled up 1 open day(s), 1 rollup row(s) written") {
		t.Fatalf("rollup = %q, %v (only the recent day is open)", out, err)
	}
	day := sessionsNow.AddDate(0, 0, -1).Format(core.DayLayout)
	if out, err = run("--day", day); err != nil || !strings.Contains(out, "1 rollup row(s)") {
		t.Fatalf("--day = %q, %v", out, err)
	}
	if s, r := sessionRows(t, cfg); s != 3 || r != 1 {
		t.Fatalf("rollup must not delete: sessions=%d rollups=%d", s, r)
	}
	// Finalize the old days with a prune, then a finalized day is refused.
	if _, err := runSessionsPrune(cfg); err != nil {
		t.Fatal(err)
	}
	old := sessionsNow.AddDate(0, 0, -35).Format(core.DayLayout)
	if _, err := run("--day", old); err == nil {
		t.Error("a day outside the window must be refused")
	}
	for _, bad := range []string{"yesterday", "2026-13-40"} {
		var ue *usageError
		if _, err := run("--day", bad); !errors.As(err, &ue) {
			t.Errorf("--day %s: err = %v, want a usage error", bad, err)
		}
	}
}

func TestSessionsUnknownSubcommand(t *testing.T) {
	c := &cli{}
	var ue *usageError
	if err := c.cmdSessions([]string{"explode"}, config.Default()); !errors.As(err, &ue) {
		t.Fatalf("err = %v, want a usage error", err)
	}
	if err := c.cmdSessions(nil, config.Default()); err != nil {
		t.Fatalf("no subcommand prints usage: %v", err)
	}
}
