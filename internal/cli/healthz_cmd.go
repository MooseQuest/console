package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/moosequest/console/internal/config"
)

const healthzUsage = `Probe a running Console server's /healthz endpoint.

Usage:
  console healthz [-addr host:port | -url <url>] [-timeout 3s]

Exits 0 when GET /healthz answers 200, and non-zero otherwise (connection
refused, timeout, or any other status). It prints nothing on success, so it is
safe to use as a Docker HEALTHCHECK in the distroless image:

  HEALTHCHECK CMD ["/console", "healthz"]

With no flags it probes the configured listen address (CONSOLE_ADDR); a
wildcard bind such as 0.0.0.0:8080 or :8080 is probed on loopback. The
endpoint is unauthenticated, so no token is needed.
`

func (c *cli) cmdHealthz(args []string, cfg config.Config) error {
	fs := flag.NewFlagSet("healthz", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(fs.Output(), healthzUsage) }
	addr := fs.String("addr", cfg.Addr, "server address to probe (host:port)")
	url := fs.String("url", "", "full /healthz URL to probe (overrides -addr)")
	timeout := fs.Duration("timeout", 3*time.Second, "probe timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	target := *url
	if target == "" {
		target = healthzURL(*addr)
	}
	// Do not follow redirects: only a direct 200 counts as healthy.
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return probeHealthz(context.Background(), hc, target, *timeout)
}

// healthzURL turns a listen address into a loopback-reachable /healthz URL.
func healthzURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		host, port = "", "8080"
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz"
}

// probeHealthz returns nil only if GET url answers 200 within timeout.
func probeHealthz(ctx context.Context, hc *http.Client, url string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("healthz: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %s answered %s", url, strings.TrimSpace(resp.Status))
	}
	return nil
}
