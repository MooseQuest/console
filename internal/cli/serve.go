package cli

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/core"
	"github.com/moosequest/console/internal/netutil"
	"github.com/moosequest/console/internal/pprofsrv"
	"github.com/moosequest/console/internal/server"
)

func (c *cli) cmdServe(args []string, cfg config.Config) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", cfg.Addr, "HTTP listen address")
	db := fs.String("db", cfg.DB, "SQLite path or DSN")
	qr := fs.Bool("qr", false, "print a QR code to open the dashboard on your phone")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg.Addr, cfg.DB = *addr, *db
	cfg.Version = c.resolveVersion()

	if err := cfg.Validate(); err != nil {
		return err
	}
	slog.SetDefault(server.NewLogger(os.Stderr, cfg.LogFormat))

	if err := checkExposure(cfg); err != nil {
		return err
	}

	ctx, cancel := signalContext()
	defer cancel()

	a, err := app.New(ctx, cfg, c.appOpts()...)
	if err != nil {
		return err
	}
	defer a.Close()

	// Audit retention housekeeping runs only here, in the long-lived server.
	// Wait for it before the store closes (defers run last-in first-out).
	pruneDone := make(chan struct{})
	go func() {
		defer close(pruneDone)
		a.RunAuditPruner(ctx)
	}()
	defer func() { cancel(); <-pruneDone }()

	// Check history pruning also runs only here; its first pass waits a full
	// interval (see docs/status.md).
	checkPruneDone := make(chan struct{})
	go func() {
		defer close(checkPruneDone)
		a.RunCheckPruner(ctx)
	}()
	defer func() { cancel(); <-checkPruneDone }()

	// Session rollups and pruning also run only here, once an hour, with the
	// first pass one interval after start (see docs/sessions.md). A store
	// without session support makes this goroutine return at once, silently.
	sessionsDone := make(chan struct{})
	go func() {
		defer close(sessionsDone)
		a.RunSessionMaintainer(ctx)
	}()
	defer func() { cancel(); <-sessionsDone }()

	// The stale sweeper also runs only here, on one replica (see docs/status.md).
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		a.RunStaleSweeper(ctx)
	}()
	defer func() { cancel(); <-sweepDone }()

	// Opt-in pprof listener (CONSOLE_PPROF_ADDR). A refused or unbindable
	// address is a startup error.
	pprofAddr, pprofRemote := pprofsrv.FromEnv()
	pp, err := pprofsrv.Start(pprofAddr, pprofRemote)
	if err != nil {
		return err
	}
	if pp != nil {
		defer pp.Shutdown(context.Background())
		fmt.Printf("console: pprof listening on %s\n", pp.Addr())
	}

	hsrv := server.New(a)
	if a.Auth != nil {
		hsrv.WithAuthenticator(a.Auth)
	}
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           hsrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Optional dedicated metrics listener (CONSOLE_METRICS_ADDR).
	var msrv *http.Server
	if h := hsrv.MetricsHandler(); h != nil && cfg.MetricsAddr != "" {
		msrv = &http.Server{
			Addr:              cfg.MetricsAddr,
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		ln, err := net.Listen("tcp", cfg.MetricsAddr)
		if err != nil {
			return fmt.Errorf("metrics listener: %w", err)
		}
		go func() { _ = msrv.Serve(ln) }()
		fmt.Printf("console: metrics listening on %s\n", ln.Addr())
	}

	// Shut the server down when the signal context is cancelled.
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = pp.Shutdown(shutCtx)
		if msrv != nil {
			_ = msrv.Shutdown(shutCtx)
		}
	}()

	fmt.Printf("console %s listening on %s (db=%s, ai=%t)\n",
		c.resolveVersion(), cfg.Addr, displayDB(cfg.DB), a.LLM != nil)
	if *qr {
		if ip, err := lanIP(); err == nil {
			_ = showQR(os.Stdout, fmt.Sprintf("http://%s:%s", ip, addrPort(cfg.Addr)), netutil.IsLoopback(cfg.Addr), addrPort(cfg.Addr))
		} else {
			fmt.Fprintf(os.Stderr, "console: -qr: could not detect LAN IP: %v\n", err)
		}
	}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	fmt.Println("console: shut down")
	return nil
}

// checkExposure enforces the startup auth policy (docs/design/auth.md 4.5): a
// non-loopback bind (main listener or CONSOLE_METRICS_ADDR) without enabled
// authentication is refused before anything listens. CONSOLE_AUTH=disabled is
// the explicit opt-out and logs a warning on every startup.
func checkExposure(cfg config.Config) error {
	var exposed []string
	if !netutil.IsLoopback(cfg.Addr) {
		exposed = append(exposed, "CONSOLE_ADDR "+cfg.Addr)
	}
	if cfg.Metrics && cfg.MetricsAddr != "" && !netutil.IsLoopback(cfg.MetricsAddr) {
		exposed = append(exposed, "CONSOLE_METRICS_ADDR "+cfg.MetricsAddr)
	}
	if len(exposed) == 0 || cfg.AuthEnabled() {
		return nil
	}
	if cfg.AuthMode == config.AuthDisabled {
		slog.Warn("authentication is DISABLED on a non-loopback bind; ensure an authenticating proxy fronts Console",
			"bind", strings.Join(exposed, ", "))
		return nil
	}
	return fmt.Errorf("refusing to start: %s is not loopback and authentication is not enabled; "+
		"either set a token (e.g. CONSOLE_ADMIN_TOKENS=$(console auth token), or CONSOLE_ADMIN_TOKENS_FILE) "+
		"or set CONSOLE_AUTH=disabled if an authenticating proxy fronts Console", strings.Join(exposed, ", "))
}

// displayDB renders the store location for the startup line with any
// credential removed: a URL's userinfo password and password query
// parameters, and a key/value DSN's password value, become "xxxxx". A plain
// SQLite path is shown as is.
func displayDB(db string) string {
	if db == "" {
		return ":memory:"
	}
	if u, err := url.Parse(db); err == nil && u.Scheme != "" && u.Host != "" {
		if u.User != nil {
			if _, ok := u.User.Password(); ok {
				u.User = url.UserPassword(u.User.Username(), "xxxxx")
			}
		}
		q := u.Query()
		changed := false
		for k := range q {
			if core.IsSecretConfigKey(k) {
				q.Set(k, "xxxxx")
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
		return u.String()
	}
	return kvPasswordRE.ReplaceAllString(db, "${1}xxxxx")
}

// kvPasswordRE matches a password in a key/value DSN ("host=h password=s"),
// quoted or not.
var kvPasswordRE = regexp.MustCompile(`(?i)(\bpassword\s*=\s*)('(?:[^'\\]|\\.)*'|\S+)`)
