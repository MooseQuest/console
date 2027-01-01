package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moosequest/console/internal/app"
	"github.com/moosequest/console/internal/config"
	"github.com/moosequest/console/internal/flags"
	"github.com/moosequest/console/internal/status"
	"github.com/moosequest/console/internal/store/sqlite"
)

// openHandler builds a Server with no authenticator (open mode) over an
// in-memory store and returns its handler.
func openHandler(t *testing.T, cfg config.Config) (http.Handler, *app.App) {
	t.Helper()
	st, err := sqlite.Open(context.Background(), "")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	a := &app.App{
		Config: cfg,
		Store:  st,
		Flags:  flags.New(st),
		Status: status.New(st, st, &status.HTTPProvider{}),
		Keys:   st,
	}
	t.Cleanup(func() { _ = a.Close() })
	return New(a).Handler(), a
}

// openReq sends one request to h with the given Host and extra headers.
func openReq(h http.Handler, method, path, host, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

var crossSite = map[string]string{
	"Origin":         "https://other.example",
	"Sec-Fetch-Site": "cross-site",
	"Content-Type":   "text/plain",
}

const flagBody = `{"key":"probe","enabled":false}`

// A page on another site, or on another localhost port, cannot write through
// the operator's browser, whether or not the browser sends Sec-Fetch-Site.
func TestOpenModeRejectsCrossSiteWrites(t *testing.T) {
	senders := map[string]map[string]string{
		"cross-site":       {"Origin": crossSite["Origin"], "Sec-Fetch-Site": "cross-site"},
		"other-port":       {"Origin": "http://localhost:3000", "Sec-Fetch-Site": "same-site"},
		"origin-only":      {"Origin": crossSite["Origin"]},
		"opaque-origin":    {"Origin": "null", "Sec-Fetch-Site": "cross-site"},
		"origin-only-port": {"Origin": "http://localhost:3000"},
	}
	for name, cfg := range map[string]config.Config{
		"loopback":      {Addr: "127.0.0.1:8080"},
		"auth-disabled": {Addr: "0.0.0.0:8080", AuthMode: config.AuthDisabled},
	} {
		t.Run(name, func(t *testing.T) {
			h, a := openHandler(t, cfg)
			for sender, base := range senders {
				for _, c := range []struct{ method, path, body, ctype string }{
					{"POST", "/api/flags", flagBody, "text/plain"},
					{"POST", "/api/components", `{"key":"c","provider":"http","config":{"url":"http://127.0.0.1:1/"}}`, "text/plain"},
					{"POST", "/api/auth/keys", `{"name":"k","scope":"admin"}`, "text/plain"},
					{"POST", "/keys", "name=k&scope=admin", "application/x-www-form-urlencoded"},
					{"DELETE", "/api/flags/probe", "", ""},
				} {
					hdr := map[string]string{}
					for k, v := range base {
						hdr[k] = v
					}
					if c.ctype != "" {
						hdr["Content-Type"] = c.ctype
					}
					rr := openReq(h, c.method, c.path, "127.0.0.1:8080", c.body, hdr)
					if rr.Code != http.StatusForbidden {
						t.Errorf("%s %s %s = %d, want 403", sender, c.method, c.path, rr.Code)
					}
				}
			}
			if fs, err := a.Store.ListFlags(context.Background()); err != nil || len(fs) != 0 {
				t.Errorf("flags after cross-site writes = %v, %v; want none", fs, err)
			}
			if ks, err := a.Keys.ListKeys(context.Background()); err != nil || len(ks) != 0 {
				t.Errorf("keys after cross-site writes = %d, %v; want none", len(ks), err)
			}
		})
	}
}

// Same-origin dashboard requests and non-browser clients keep working.
func TestOpenModeAllowsSameOriginAndAPIClients(t *testing.T) {
	h, _ := openHandler(t, config.Config{Addr: "127.0.0.1:8080"})

	// A non-browser client sends neither Origin nor Sec-Fetch-Site.
	if rr := openReq(h, "POST", "/api/flags", "127.0.0.1:8080", flagBody, nil); rr.Code != http.StatusCreated {
		t.Fatalf("API client create = %d, want 201", rr.Code)
	}
	// The dashboard posts same-origin.
	same := map[string]string{"Origin": "http://localhost:8080", "Sec-Fetch-Site": "same-origin"}
	if rr := openReq(h, "POST", "/flags/probe/toggle", "localhost:8080", "", same); rr.Code != http.StatusOK {
		t.Fatalf("same-origin toggle = %d, want 200", rr.Code)
	}
	// Cross-site reads are not blocked here; the browser's same-origin policy
	// keeps the response from the other site.
	if rr := openReq(h, "GET", "/api/flags", "127.0.0.1:8080", "", crossSite); rr.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200", rr.Code)
	}
}

// On the default loopback bind a rebound name cannot reach any route.
func TestOpenModeHostCheck(t *testing.T) {
	h, _ := openHandler(t, config.Config{Addr: "127.0.0.1:8080"})
	for host, want := range map[string]int{
		"127.0.0.1:8080":                  http.StatusOK,
		"localhost:8080":                  http.StatusOK,
		"LOCALHOST:8080":                  http.StatusOK,
		"localhost":                       http.StatusOK,
		"[::1]:8080":                      http.StatusOK,
		"127.0.0.2:9000":                  http.StatusOK,
		"attacker.example:8080":           http.StatusForbidden,
		"localhost.attacker.example:8080": http.StatusForbidden,
		"127.0.0.1.attacker.example":      http.StatusForbidden,
		"192.0.2.10:8080":                 http.StatusForbidden,
	} {
		if rr := openReq(h, "GET", "/api/flags", host, "", nil); rr.Code != want {
			t.Errorf("GET /api/flags with Host %q = %d, want %d", host, rr.Code, want)
		}
	}
	// A rebound page is same-origin to itself, so the Host check is what
	// stops it minting a key.
	rebound := map[string]string{"Origin": "http://attacker.example:8080", "Sec-Fetch-Site": "same-origin"}
	rr := openReq(h, "POST", "/api/auth/keys", "attacker.example:8080", `{"name":"k","scope":"admin"}`, rebound)
	if rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "csk_") {
		t.Fatalf("rebound key mint = %d %q, want 403 and no key", rr.Code, rr.Body.String())
	}
}

// A trusted origin is an allowed Host, and CONSOLE_AUTH=disabled leaves Host
// to the fronting proxy.
func TestOpenModeHostCheckExemptions(t *testing.T) {
	h, _ := openHandler(t, config.Config{Addr: "127.0.0.1:8080", TrustedOrigins: []string{"https://console.example.com"}})
	if rr := openReq(h, "GET", "/api/flags", "console.example.com", "", nil); rr.Code != http.StatusOK {
		t.Errorf("trusted origin Host = %d, want 200", rr.Code)
	}
	if rr := openReq(h, "GET", "/api/flags", "other.example.com", "", nil); rr.Code != http.StatusForbidden {
		t.Errorf("untrusted Host = %d, want 403", rr.Code)
	}

	h, _ = openHandler(t, config.Config{Addr: "127.0.0.1:8080", AuthMode: config.AuthDisabled})
	if rr := openReq(h, "GET", "/api/flags", "console.example.com", "", nil); rr.Code != http.StatusOK {
		t.Errorf("auth disabled: proxied Host = %d, want 200", rr.Code)
	}
}
