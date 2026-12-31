package app

import (
	"context"
	"strings"
	"testing"

	"github.com/moosequest/console/internal/auth"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/obs"
	"github.com/moosequest/console/internal/status"
	"github.com/moosequest/console/internal/store"
	"github.com/moosequest/console/internal/store/sqlite"
)

func TestNewSetsObs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		metrics bool
	}{{"enabled", true}, {"disabled", false}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.DB = ":memory:"
			cfg.Metrics = tc.metrics
			a, err := New(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			if a.Obs == nil {
				t.Fatal("App.Obs is nil")
			}
			if _, isMem := a.Obs.(*obs.Memory); isMem != tc.metrics {
				t.Fatalf("Memory=%v, want %v", isMem, tc.metrics)
			}
		})
	}
}

func TestNewWiresAuth(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   string
		tokens []string
		want   bool
	}{
		{"no tokens", config.AuthAuto, nil, false},
		{"tokens", config.AuthAuto, []string{"t"}, true},
		{"disabled", config.AuthDisabled, []string{"t"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.DB = ":memory:"
			cfg.AuthMode = tc.mode
			cfg.Tokens.Admin = tc.tokens
			a, err := New(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			if (a.Auth != nil) != tc.want {
				t.Fatalf("Auth set = %v, want %v", a.Auth != nil, tc.want)
			}
			// The SQLite store implements auth.KeyStore (detected before
			// obs.WrapStore hides it), so managed keys chain behind the
			// static tokens.
			if a.Keys == nil {
				t.Fatal("App.Keys is nil for the SQLite store")
			}
			if _, isChain := a.Auth.(*auth.Chain); tc.want && !isChain {
				t.Fatalf("Auth = %T, want *auth.Chain with a KeyStore", a.Auth)
			}
		})
	}
}

func TestNewRegistersRuntimeCollector(t *testing.T) {
	cfg := config.Default()
	cfg.DB = ":memory:"
	cfg.Version = "v9.9.9"
	a, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	var sb strings.Builder
	if err := a.Obs.(*obs.Memory).WritePrometheus(&sb); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sb.String(), `console_build_info{version="v9.9.9"} 1`) {
		t.Fatalf("missing build_info:\n%s", sb.String())
	}
}

func TestNewSetsSessionsForSQLite(t *testing.T) {
	cfg := config.Default()
	cfg.DB = ":memory:"
	a, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.Sessions == nil {
		t.Fatal("App.Sessions is nil for the SQLite store")
	}
	if a.SessionRetention == nil {
		t.Fatal("App.SessionRetention is nil for the SQLite store")
	}
	if _, err := a.Sessions.ListSessions(context.Background(), core.SessionFilter{}); err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
}

// pluginLike mirrors the plugin client: it embeds the store.Store interface,
// so only Store's methods are promoted.
type pluginLike struct{ store.Store }

func TestSessionStoreOf(t *testing.T) {
	sq, err := sqlite.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sq.Close()
	if sessionStoreOf(sq) == nil {
		t.Error("SQLite store: want a SessionStore")
	}
	// Wrapping hides the optional interface, which is why New detects it
	// before obs.WrapStore.
	if sessionStoreOf(obs.WrapStore(sq, obs.Nop)) != nil {
		t.Error("obs-wrapped store should not expose SessionStore")
	}
	if sessionRetentionOf(sq) == nil {
		t.Error("SQLite store: want a SessionRetention")
	}
	if sessionRetentionOf(obs.WrapStore(sq, obs.Nop)) != nil || sessionRetentionOf(pluginLike{sq}) != nil {
		t.Error("a wrapped or plugin-style store must leave SessionRetention nil")
	}
	if sessionStoreOf(pluginLike{sq}) != nil {
		t.Error("plugin-style store: want nil")
	}
	// The Postgres backend implements SessionStore (asserted in its package),
	// but it is only reachable through console-plugin-postgres, whose
	// host-side client is the plugin-style store above. This package must not
	// import the Postgres store, or contrib/otel's go.sum would need pgx.
}

func TestNewWiresAttention(t *testing.T) {
	for _, notify := range []bool{false, true} {
		cfg := config.Default()
		cfg.DB = ":memory:"
		cfg.AttentionNotify = notify
		a, err := New(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if a.Sessions == nil || !a.Status.HasSessions() {
			t.Error("SQLite store: the attention rollup should be on")
		}
		_ = a.Close()
	}
	// A store without session support leaves the rollup off.
	e := status.New(pluginLike{}, pluginLike{})
	e.SetSessions(sessionStoreOf(pluginLike{}))
	if e.HasSessions() {
		t.Error("plugin-style store: the attention rollup should be off")
	}
}
