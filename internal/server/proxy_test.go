package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/moosequest/console/internal/config"
)

// proxied sends a request as if forwarded by a reverse proxy: the TCP peer is
// the proxy, host is the (possibly rewritten) Host, and hdr are extra headers.
func (e *loginEnv) proxied(method, path, host string, form url.Values, hdr map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	req.RemoteAddr = "192.0.2.1:9999" // the proxy
	req.Host = host
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	return rr
}

func (e *loginEnv) failFrom(ip string) int {
	return e.proxied("POST", "/login", "console.internal", url.Values{"token": {"bad"}},
		map[string]string{"X-Forwarded-For": ip}).Code
}

func lockout(e *loginEnv, ip string) {
	for i := 0; i < 4; i++ {
		e.failFrom(ip)
	}
}

func TestClientIPHeaderSeparatesBuckets(t *testing.T) {
	e := newLoginEnv(t, config.Config{ClientIPHeader: "X-Forwarded-For"})
	lockout(e, "198.51.100.10")
	if got := e.failFrom("198.51.100.10"); got != http.StatusTooManyRequests {
		t.Fatalf("locked client = %d, want 429", got)
	}
	// A second client behind the same proxy has its own bucket.
	if got := e.failFrom("198.51.100.20"); got != http.StatusUnauthorized {
		t.Fatalf("other client = %d, want 401", got)
	}
}

func TestClientIPHeaderOffIgnoresForwardedFor(t *testing.T) {
	e := newLoginEnv(t, config.Config{})
	lockout(e, "198.51.100.10")
	// Unchanged behavior: all clients share the proxy's peer address.
	if got := e.failFrom("198.51.100.20"); got != http.StatusTooManyRequests {
		t.Fatalf("other client = %d, want 429 (shared bucket)", got)
	}
}

func TestClientIPHeaderRightmostAndFallback(t *testing.T) {
	s := &Server{app: newMetricsApp(t, nil, config.Config{ClientIPHeader: "X-Forwarded-For"})}
	mk := func(v ...string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "192.0.2.1:1"
		for _, x := range v {
			r.Header.Add("X-Forwarded-For", x)
		}
		return r
	}
	cases := []struct {
		name string
		r    *http.Request
		want string
	}{
		{"single", mk("198.51.100.5"), "198.51.100.5"},
		{"spoofed prefix ignored", mk("203.0.113.9, 198.51.100.5"), "198.51.100.5"},
		{"multiple header lines", mk("203.0.113.9", "198.51.100.5"), "198.51.100.5"},
		{"ipv6", mk("2001:db8::1"), "2001:db8::1"},
		{"missing falls back to peer", mk(), "192.0.2.1"},
		{"garbage falls back to peer", mk("not-an-ip"), "192.0.2.1"},
	}
	for _, c := range cases {
		if got := s.clientKey(c.r); got != c.want {
			t.Errorf("%s: key %q, want %q", c.name, got, c.want)
		}
	}
}

func TestHostRewritingProxyNeedsTrustedOrigin(t *testing.T) {
	const origin = "https://console.example.com"
	post := func(e *loginEnv) int {
		// The browser sends the public Origin; the proxy rewrites Host.
		return e.proxied("POST", "/login", "console.internal", url.Values{"token": {tokWrite}},
			map[string]string{"Origin": origin}).Code
	}
	if got := post(newLoginEnv(t, config.Config{})); got != http.StatusForbidden {
		t.Fatalf("untrusted origin = %d, want 403", got)
	}
	e := newLoginEnv(t, config.Config{TrustedOrigins: []string{origin}})
	rr := e.proxied("POST", "/login", "console.internal", url.Values{"token": {tokWrite}},
		map[string]string{"Origin": origin})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("trusted origin login = %d, want 303", rr.Code)
	}
	// Dashboard POST with a session passes CSRF too.
	c, tok := csrfSession(t, e)
	out := e.proxied("POST", "/logout", "console.internal", url.Values{"csrf_token": {tok}},
		map[string]string{"Origin": origin}, c)
	if out.Code != http.StatusSeeOther {
		t.Fatalf("logout via rewritten Host = %d, want 303", out.Code)
	}
	// An unlisted origin is still refused.
	bad := e.proxied("POST", "/login", "console.internal", url.Values{"token": {tokWrite}},
		map[string]string{"Origin": "https://evil.example.net"})
	if bad.Code != http.StatusForbidden {
		t.Fatalf("other origin = %d, want 403", bad.Code)
	}
}

func TestClientKeyNormalizes(t *testing.T) {
	e := newLoginEnv(t, config.Config{ClientIPHeader: "X-Forwarded-For"})
	cases := map[string]string{
		"198.51.100.7,":             "192.0.2.1",
		"":                          "192.0.2.1",
		"::ffff:198.51.100.7":       "198.51.100.7",
		"fe80::1%eth0":              "fe80::1",
		"203.0.113.9, 198.51.100.8": "198.51.100.8",
	}
	for in, want := range cases {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "192.0.2.1:9999"
		req.Header.Set("X-Forwarded-For", in)
		if got := e.srv.clientKey(req); got != want {
			t.Errorf("XFF %q: got %q want %q", in, got, want)
		}
	}
}
