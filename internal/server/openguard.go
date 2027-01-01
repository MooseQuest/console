package server

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/netutil"
)

// Open mode is Console without an authenticator: the default loopback
// quickstart with no token configured, and CONSOLE_AUTH=disabled behind an
// authenticating proxy. Every request that reaches the handlers is trusted
// there, so the requests a browser sends on behalf of another site must be
// turned away before they do:
//
//   - an unsafe request must pass the Origin / Sec-Fetch-Site check that the
//     dashboard already applies with auth on. Non-browser clients send neither
//     header and are unaffected; CONSOLE_TRUSTED_ORIGINS covers a proxy that
//     rewrites Host.
//   - on the default loopback bind the Host header must name loopback or a
//     trusted origin, which defeats DNS rebinding. With CONSOLE_AUTH=disabled
//     the fronting proxy owns the public name, so Host is left to it.

const openHostHint = "forbidden: unrecognized Host header; reach Console by a loopback address " +
	"or add this origin to CONSOLE_TRUSTED_ORIGINS"

// openGuard fronts the mux when no authenticator is configured.
func (s *Server) openGuard(next *http.ServeMux) http.Handler {
	cfg := s.app.Config
	checkHost := cfg.AuthMode != config.AuthDisabled && netutil.IsLoopback(cfg.Addr)
	trusted := trustedHosts(cfg.TrustedOrigins)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if checkHost && !openHostAllowed(r.Host, trusted) {
			_, pattern := next.Handler(r)
			s.log.Warn("request host not allowed", "method", r.Method, "route", pattern,
				"request_id", RequestID(r.Context()))
			writeJSON(w, http.StatusForbidden, errBody{Error: openHostHint})
			return
		}
		if isMutating(r.Method) {
			if err := s.crossOrigin.Check(r); err != nil {
				_, pattern := next.Handler(r)
				s.csrfDeny(w, r, pattern, csrfReasonCrossOrigin)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// trustedHosts returns the lower-cased host[:port] of each configured trusted
// origin. Entries that do not parse are skipped (config validation rejects
// them at startup).
func trustedHosts(origins []string) map[string]bool {
	out := make(map[string]bool, len(origins))
	for _, o := range origins {
		if u, err := url.Parse(o); err == nil && u.Host != "" {
			out[strings.ToLower(u.Host)] = true
		}
	}
	return out
}

// openHostAllowed reports whether a Host header value names loopback
// ("localhost" or a loopback IP literal, any port) or a trusted origin.
func openHostAllowed(hostport string, trusted map[string]bool) bool {
	hostport = strings.ToLower(hostport)
	if hostport == "" {
		return false
	}
	if trusted[hostport] {
		return true
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
