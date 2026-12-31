// Package app is Console's composition root. It wires the configured storage
// backend, the flag and status engines, and the LLM provider into a single App
// value that the server, CLI, and onboarding flows depend on. Nothing here
// contains business logic — it only assembles the pieces.
package app

import (
	"context"
	"fmt"

	"github.com/moosequest/console/internal/auth"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/flags"
	"github.com/moosequest/console/internal/llm"
	"github.com/moosequest/console/internal/notify"
	"github.com/moosequest/console/internal/obs"
	"github.com/moosequest/console/internal/plugin"
	"github.com/moosequest/console/internal/status"
	"github.com/moosequest/console/internal/store"
	"github.com/moosequest/console/internal/store/sqlite"
)

// App holds the assembled, ready-to-use Console subsystems.
type App struct {
	Config config.Config
	Store  store.Store
	Flags  *flags.Engine
	Status *status.Engine
	// LLM is the AI-Assisted onboarding provider. It is nil when no provider is
	// configured; callers must treat AI-Assisted mode as unavailable in that
	// case and fall back to Human mode.
	LLM llm.Provider
	// Notify fans status transitions and flag changes out to registered sinks.
	// Always non-nil; sinks are out-of-process notifier plugins (e.g. Slack).
	Notify *notify.Dispatcher
	// Obs is the instrumentation Recorder. Always non-nil: obs.Nop when
	// cfg.Metrics is false, otherwise an in-memory registry (*obs.Memory).
	Obs obs.Recorder
	// Auth authenticates API requests. Nil when auth is not enabled (no tokens
	// configured, or CONSOLE_AUTH=disabled); the server then runs open.
	Auth auth.Authenticator
	// Keys is the managed-key and audit store. Nil when the backend does not
	// implement auth.KeyStore (e.g. a plugin store).
	Keys auth.KeyStore
	// History is the check history and pruning seam. Nil when the backend does
	// not implement store.CheckHistory (e.g. a plugin store); the history route
	// then answers 501 and the pruner does not run.
	History store.CheckHistory
	// Sessions is the agent-session store. Nil when the backend does not
	// implement store.SessionStore (a plugin store, which today includes
	// every Postgres deployment); session ingest then answers 501.
	Sessions store.SessionStore
	// SessionRetention rolls up and prunes sessions. Nil exactly when the
	// backend has no session support (a store plugin): the maintenance job
	// then does nothing and logs nothing.
	SessionRetention store.SessionRetention

	// closers tears down loaded plugin subprocesses (notifiers) on Close.
	closers []func() error
}

// Option customizes New.
type Option func(*options)

type options struct {
	recorder func(config.Config) obs.Recorder
}

// WithRecorder overrides the Recorder factory. A nil factory is ignored.
func WithRecorder(f func(cfg config.Config) obs.Recorder) Option {
	return func(o *options) {
		if f != nil {
			o.recorder = f
		}
	}
}

// DefaultRecorder is the default Recorder factory: obs.Nop when cfg.Metrics is
// false, otherwise an in-memory registry with the Go runtime and build_info
// collector attached.
func DefaultRecorder(cfg config.Config) obs.Recorder {
	if !cfg.Metrics {
		return obs.Nop
	}
	mem := obs.NewMemory()
	version := cfg.Version
	if version == "" {
		version = "unknown"
	}
	mem.AddCollector(obs.RuntimeCollector(version))
	return mem
}

// New assembles an App from cfg. It opens the storage backend, constructs the
// flag and status engines (registering the built-in HTTP status provider),
// loads notifier and status-provider plugins, and selects the LLM provider when
// one is configured (all out-of-process). The caller owns Close.
func New(ctx context.Context, cfg config.Config, opts ...Option) (*App, error) {
	o := options{recorder: DefaultRecorder}
	for _, opt := range opts {
		opt(&o)
	}

	st, err := openStore(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}

	// Detect the optional key store on the concrete backend: obs.WrapStore
	// only forwards store.Store and would hide it.
	keyStore, _ := st.(auth.KeyStore)
	history, _ := st.(store.CheckHistory)
	sessions := sessionStoreOf(st)
	sessionRetention := sessionRetentionOf(st)

	rec := o.recorder(cfg)
	st = obs.WrapStore(st, rec)

	a := &App{
		Obs:    rec,
		Config: cfg,
		Store:  st,
		Flags:  flags.New(st),
		Status: status.New(st, st, obs.WrapProvider(&status.HTTPProvider{}, rec)),
		Notify: notify.NewDispatcher(),
		Keys:   keyStore,

		History:  history,
		Sessions: sessions,

		SessionRetention: sessionRetention,
	}

	if cfg.AuthEnabled() {
		static := auth.NewStatic(map[auth.Scope][]string{
			auth.Admin: cfg.Tokens.Admin,
			auth.Write: cfg.Tokens.Write,
			auth.Read:  cfg.Tokens.Read,
			auth.Eval:  cfg.Tokens.Eval,
		})
		// Managed keys are optional: only stores implementing auth.KeyStore
		// (not plugin stores) add them behind the static tokens.
		if keyStore != nil {
			a.Auth = auth.NewChain(static, keyStore)
		} else {
			a.Auth = static
		}
	}

	// A nil Sessions (a store plugin) leaves the attention rollup off.
	a.Status.SetSessions(sessions)
	a.Status.SetDerivedNotify(cfg.AttentionNotify)

	a.Flags.SetRecorder(rec)
	a.Notify.SetRecorder(rec)

	if err := a.loadPlugins(cfg); err != nil {
		_ = a.Close()
		return nil, err
	}

	// Wire the engines to the dispatcher only when something is listening, so
	// emission (and the extra read it costs) is skipped when no sink is set up.
	if a.Notify.Len() > 0 {
		a.Status.SetEmitter(a.Notify.Emit)
		a.Flags.SetEmitter(a.Notify.Emit)
	}
	return a, nil
}

// openStore opens the storage backend. When cfg.StorePlugin is set it launches
// that out-of-process plugin (e.g. Postgres) and uses it over gRPC; otherwise it
// uses the built-in SQLite backend. The core does not import any plugin-only
// backend — those live in their own plugin executables.
func openStore(ctx context.Context, cfg config.Config) (store.Store, error) {
	if cfg.StorePlugin != "" {
		return plugin.LoadStore(cfg.StorePlugin)
	}
	return sqlite.Open(ctx, cfg.DB)
}

// loadPlugins launches every configured out-of-process seam plugin — notifier
// sinks, status providers, and the LLM provider — registering each and
// recording a closer so its subprocess is stopped on Close. On any failure it
// returns the error; New calls a.Close to tear down whatever was already loaded.
func (a *App) loadPlugins(cfg config.Config) error {
	for _, path := range cfg.NotifyPlugins {
		n, closeFn, err := plugin.LoadNotifier(path)
		if err != nil {
			return fmt.Errorf("load notifier plugin: %w", err)
		}
		a.closers = append(a.closers, closeFn)
		a.Notify.Register(n)
	}

	for _, path := range cfg.StatusPlugins {
		p, closeFn, err := plugin.LoadStatusProvider(path)
		if err != nil {
			return fmt.Errorf("load status plugin: %w", err)
		}
		a.closers = append(a.closers, closeFn)
		a.Status.Register(obs.WrapProvider(p, a.Obs))
	}

	if cfg.LLMPlugin != "" {
		p, closeFn, err := plugin.LoadLLM(cfg.LLMPlugin)
		if err != nil {
			return fmt.Errorf("load llm plugin: %w", err)
		}
		a.closers = append(a.closers, closeFn)
		a.LLM = p
	} else {
		a.LLM = nil
	}

	return nil
}

// Close releases the App's resources: it stops any loaded plugin subprocesses
// (notifiers) and closes the store (which, for a store plugin, stops that
// subprocess too).
func (a *App) Close() error {
	for _, c := range a.closers {
		_ = c()
	}
	if a.Store != nil {
		return a.Store.Close()
	}
	return nil
}

// sessionStoreOf returns st as a store.SessionStore, or nil when the backend
// does not implement it. It must be called on the concrete store: wrappers
// such as obs.WrapStore and the plugin client only forward store.Store and
// would hide the optional interface.
func sessionStoreOf(st store.Store) store.SessionStore {
	ss, _ := st.(store.SessionStore)
	return ss
}

// sessionRetentionOf returns st as a store.SessionRetention, or nil when the
// backend does not implement it. Like sessionStoreOf it must see the concrete
// store.
func sessionRetentionOf(st store.Store) store.SessionRetention {
	sr, _ := st.(store.SessionRetention)
	return sr
}
