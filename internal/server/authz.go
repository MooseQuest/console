package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/moosequest/console/internal/auth"
	"github.com/moosequest/console/internal/obs"
)

// scopeRule is the authorization requirement for one mux pattern.
type scopeRule struct {
	// exempt routes are served without authentication.
	exempt bool
	// scope is the minimum scope required when not exempt.
	scope auth.Scope
}

var exempt = scopeRule{exempt: true}

func need(s auth.Scope) scopeRule { return scopeRule{scope: s} }

// routeScopes is the single route-to-scope table, keyed by mux pattern (see
// docs/design/auth.md section 3.2). A matched pattern with no entry is denied
// when auth is enabled, and TestRouteScopesCoverMux fails the build for it, so
// a new route cannot be exposed silently. Entries for /metrics (registered
// only when metrics are on) and the login routes (#75) may precede their
// registration.
var routeScopes = map[string]scopeRule{
	// Unauthenticated always.
	"GET /healthz": exempt,
	"GET /static/": exempt,
	"GET /login":   exempt,
	"POST /login":  exempt,
	"POST /logout": exempt,

	// eval.
	"POST /api/flags/{key}/evaluate": need(auth.Eval),

	// read.
	"GET /api/health":                  need(auth.Read),
	"GET /api/flags":                   need(auth.Read),
	"GET /api/flags/{key}":             need(auth.Read),
	"GET /api/components":              need(auth.Read),
	"GET /api/components/{key}":        need(auth.Read),
	"GET /api/components/{key}/checks": need(auth.Read),
	"GET /api/sessions":                need(auth.Read),
	"GET /{$}":                         need(auth.Read),
	"GET /flags":                       need(auth.Read),
	"GET /status":                      need(auth.Read),
	"GET /status/fragment":             need(auth.Read),
	"GET /sessions":                    need(auth.Read),
	"GET /sessions/fragment":           need(auth.Read),
	"GET /metrics":                     need(auth.Read),

	// ingest: the only route an ingest-scope key reaches. write and admin keys
	// satisfy it too (see auth.Scope.Allows).
	"POST /api/ingest": need(auth.Ingest),

	// write.
	"POST /api/flags":                   need(auth.Write),
	"PUT /api/flags/{key}":              need(auth.Write),
	"DELETE /api/flags/{key}":           need(auth.Write),
	"POST /api/components":              need(auth.Write),
	"PUT /api/components/{key}":         need(auth.Write),
	"DELETE /api/components/{key}":      need(auth.Write),
	"POST /api/components/{key}/check":  need(auth.Write),
	"POST /api/components/{key}/result": need(auth.Write),
	"POST /flags/{key}/toggle":          need(auth.Write),
	"POST /status/{key}/check":          need(auth.Write),

	// admin (managed keys and audit log; 501 when there is no KeyStore).
	"POST /api/auth/keys":        need(auth.Admin),
	"GET /api/auth/keys":         need(auth.Admin),
	"DELETE /api/auth/keys/{id}": need(auth.Admin),
	"PATCH /api/auth/keys/{id}":  need(auth.Admin),
	"GET /api/auth/audit":        need(auth.Admin),

	// admin dashboard pages for the same keys (see keysui.go).
	"GET /keys":              need(auth.Admin),
	"POST /keys":             need(auth.Admin),
	"POST /keys/{id}/revoke": need(auth.Admin),
	"GET /keys/audit":        need(auth.Admin),
}

type principalKey struct{}

// PrincipalFrom returns the authenticated Principal stored in ctx by the auth
// middleware. ok is false when auth is disabled or the route is exempt.
func PrincipalFrom(ctx context.Context) (auth.Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(auth.Principal)
	return p, ok
}

// WithAuthenticator enables authentication and scope enforcement using a and
// returns s. A nil a (the default) leaves the middleware an inert pass-through
// so behaviour is unchanged until configuration supplies an Authenticator.
// Call before Handler.
func (s *Server) WithAuthenticator(a auth.Authenticator) *Server {
	s.authn = a
	return s
}

// Bounded reasons for console_auth_failures_total; never token-derived.
const (
	reasonUnauthenticated = "unauthenticated"
	reasonForbidden       = "forbidden"
	reasonUnknownRoute    = "unknown_route"
)

// authMiddleware enforces routeScopes in front of the mux. The pattern is
// resolved with mux.Handler (the mux itself only sets r.Pattern while serving).
// Unmatched requests (404/405) pass through to the mux unchanged.
func (s *Server) authMiddleware(next *http.ServeMux) http.Handler {
	if s.authn == nil {
		return s.openGuard(next)
	}
	rec := s.app.Obs
	if rec == nil {
		rec = obs.Nop
	}
	failures := map[string]obs.Counter{}
	for _, reason := range []string{reasonUnauthenticated, reasonForbidden, reasonUnknownRoute} {
		failures[reason] = rec.Counter("console_auth_failures_total", obs.L("reason", reason))
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := next.Handler(r)
		if pattern == "" {
			next.ServeHTTP(w, r)
			return
		}
		// Record the matched pattern on the original request now, so denied
		// requests (which return before the mux runs) are still logged and
		// counted under their route rather than "unmatched".
		r.Pattern = pattern
		rule, known := routeScopes[pattern]
		if known && rule.exempt {
			next.ServeHTTP(w, r)
			return
		}
		mutating := isMutating(r.Method)
		sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		p, csrf, viaCookie, err := s.authenticate(r)
		switch {
		case err != nil:
			if !errors.Is(err, auth.ErrUnauthenticated) {
				s.log.Error("authenticator error", "request_id", RequestID(r.Context()))
			}
			failures[reasonUnauthenticated].Inc()
			switch {
			case wantsHTML(r):
				// Browser navigation: send to the login form.
				http.Redirect(sr, r, "/login", http.StatusSeeOther)
			case r.Header.Get("HX-Request") != "":
				// htmx swap: have the client navigate to the login form.
				sr.Header().Set("HX-Redirect", "/login")
				sr.Header().Set("WWW-Authenticate", "Bearer")
				writeJSON(sr, http.StatusUnauthorized, errBody{Error: "unauthorized"})
			default:
				sr.Header().Set("WWW-Authenticate", "Bearer")
				writeJSON(sr, http.StatusUnauthorized, errBody{Error: "unauthorized"})
			}
			s.audit(r, pattern, "-", 0, sr.status, mutating)
			return
		case !known:
			failures[reasonUnknownRoute].Inc()
			writeJSON(sr, http.StatusForbidden, errBody{Error: "forbidden"})
			s.audit(r, pattern, p.Name, p.Scope, sr.status, mutating)
			return
		case !p.Scope.Allows(rule.scope):
			failures[reasonForbidden].Inc()
			writeJSON(sr, http.StatusForbidden, errBody{Error: "forbidden"})
			s.audit(r, pattern, p.Name, p.Scope, sr.status, mutating)
			return
		}

		// CSRF applies only to cookie-authenticated unsafe requests; bearer
		// clients carry no ambient credential and are exempt.
		if viaCookie && mutating {
			if reason := s.csrfCheck(r, csrf); reason != "" {
				s.csrfDeny(sr, r, pattern, reason)
				s.audit(r, pattern, p.Name, p.Scope, sr.status, mutating)
				return
			}
		}

		ctx := context.WithValue(r.Context(), principalKey{}, p)
		if viaCookie {
			ctx = context.WithValue(ctx, csrfKey{}, csrf)
		}
		r2 := r.WithContext(ctx)
		// The mux records the matched pattern on r2; propagate it back so
		// outer middleware (logging, metrics) see it.
		defer func() { r.Pattern = r2.Pattern }()
		next.ServeHTTP(sr, r2)
		s.audit(r, pattern, p.Name, p.Scope, sr.status, mutating)
	})
}

// authenticate resolves the request's principal: an Authorization header takes
// precedence (API clients never fall back to cookies); otherwise a valid
// session cookie is accepted. viaCookie reports a session login, in which case
// csrf is the session's CSRF token.
func (s *Server) authenticate(r *http.Request) (p auth.Principal, csrf string, viaCookie bool, err error) {
	if r.Header.Get("Authorization") != "" {
		p, err = s.authn.Authenticate(r)
		return p, "", false, err
	}
	if p, csrf, ok := s.sessionAuth(r); ok {
		return p, csrf, true, nil
	}
	return auth.Principal{}, "", false, auth.ErrUnauthenticated
}

// isMutating reports whether m is a state-changing method.
func isMutating(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// audit logs one line per mutating request: principal name, scope, method,
// route pattern, status and request ID. It never logs credentials, bodies or
// config values.
func (s *Server) audit(r *http.Request, pattern, name string, sc auth.Scope, status int, mutating bool) {
	if !mutating {
		return
	}
	scope := "-"
	if sc.Valid() {
		scope = sc.String()
	}
	s.log.Info("audit",
		"principal", name,
		"scope", scope,
		"method", r.Method,
		"route", pattern,
		"status", status,
		"request_id", RequestID(r.Context()))
}
