package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
)

var checksNow = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

// checksDB seeds a file database with one component and 45 daily checks ending
// at checksNow, and returns a config pointing at it.
func checksDB(t *testing.T, cfg config.Config) config.Config {
	t.Helper()
	ctx := context.Background()
	cfg.DB = filepath.Join(t.TempDir(), "c.db")
	a, err := app.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.Store.CreateComponent(ctx, core.Component{Key: "api"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 45; i++ {
		c := core.Check{Component: "api", State: core.StateOperational, CheckedAt: checksNow.Add(-time.Duration(44-i) * 24 * time.Hour)}
		if err := a.Store.RecordCheck(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func countChecks(t *testing.T, cfg config.Config) int {
	t.Helper()
	a, err := app.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	cs, err := a.History.ListChecks(context.Background(), "api", time.Time{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return len(cs)
}

func runPrune(cfg config.Config, args ...string) (string, error) {
	var out bytes.Buffer
	err := checksPrune(context.Background(), args, &out, cfg, func() (*app.App, error) {
		return app.New(context.Background(), cfg)
	}, func() time.Time { return checksNow })
	return out.String(), err
}

func TestChecksPruneDryRunDeletesNothing(t *testing.T) {
	cfg := checksDB(t, config.Config{CheckRetentionDays: 30})
	out, err := runPrune(cfg, "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Dry run: 14 check rows would be deleted") || !strings.Contains(out, "Nothing was deleted") {
		t.Errorf("out = %q", out)
	}
	if got := countChecks(t, cfg); got != 45 {
		t.Fatalf("dry run left %d rows, want 45", got)
	}
}

func TestChecksPruneUsesConfiguredRetention(t *testing.T) {
	cfg := checksDB(t, config.Config{CheckRetentionDays: 30})
	out, err := runPrune(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Deleted 14 check rows") {
		t.Errorf("out = %q", out)
	}
	if got := countChecks(t, cfg); got != 31 {
		t.Fatalf("left %d rows, want 31", got)
	}
}

func TestChecksPruneFlagsOverrideConfig(t *testing.T) {
	cfg := checksDB(t, config.Config{CheckRetentionDays: 30})
	if _, err := runPrune(cfg, "--older-than", "10d"); err != nil {
		t.Fatal(err)
	}
	if got := countChecks(t, cfg); got != 11 {
		t.Fatalf("--older-than 10d left %d rows, want 11", got)
	}
	if _, err := runPrune(cfg, "--max-rows", "3"); err != nil {
		t.Fatal(err)
	}
	if got := countChecks(t, cfg); got != 3 {
		t.Fatalf("--max-rows 3 left %d rows, want 3", got)
	}
}

func TestChecksPruneForeverNeedsAFlag(t *testing.T) {
	cfg := checksDB(t, config.Config{CheckRetentionDays: 0})
	_, err := runPrune(cfg)
	var ue *usageError
	if err == nil || !errors.As(err, &ue) || !strings.Contains(err.Error(), "keep forever") {
		t.Fatalf("err = %v, want a usage error about keep forever", err)
	}
	if got := countChecks(t, cfg); got != 45 {
		t.Fatalf("rows changed: %d", got)
	}
	// A cap-only configuration is a valid default.
	cfg.CheckMaxRowsPerComponent = 5
	if _, err := runPrune(cfg); err != nil {
		t.Fatal(err)
	}
	if got := countChecks(t, cfg); got != 5 {
		t.Fatalf("cap-only default left %d rows, want 5", got)
	}
}

func TestChecksPruneRejectsBadArguments(t *testing.T) {
	cfg := config.Config{CheckRetentionDays: 30, DB: filepath.Join(t.TempDir(), "never-opened.db")}
	for _, args := range [][]string{
		{"--older-than", "0"},
		{"--older-than", "-5d"},
		{"--older-than", "soon"},
		{"--max-rows", "-1"},
		{"extra"},
		{"--bogus"},
	} {
		opened := false
		var out bytes.Buffer
		err := checksPrune(context.Background(), args, &out, cfg, func() (*app.App, error) {
			opened = true
			return nil, nil
		}, func() time.Time { return checksNow })
		var ue *usageError
		if err == nil || !errors.As(err, &ue) {
			t.Errorf("%v: err = %v, want a usage error", args, err)
		}
		if opened {
			t.Errorf("%v opened the database before validating", args)
		}
	}
}

func TestChecksPruneHelp(t *testing.T) {
	var out bytes.Buffer
	if err := checksPrune(context.Background(), []string{"-h"}, &out, config.Config{}, nil, time.Now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "--dry-run") {
		t.Errorf("help = %q", out.String())
	}
}
