package cli

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/moosequest/console/internal/config"
)

func TestHealthzURL(t *testing.T) {
	for in, want := range map[string]string{
		"127.0.0.1:8080": "http://127.0.0.1:8080/healthz",
		"0.0.0.0:9000":   "http://127.0.0.1:9000/healthz",
		":8080":          "http://127.0.0.1:8080/healthz",
		"[::]:8081":      "http://127.0.0.1:8081/healthz",
		"example.com:80": "http://example.com:80/healthz",
		"garbage":        "http://127.0.0.1:8080/healthz",
	} {
		if got := healthzURL(in); got != want {
			t.Errorf("healthzURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCmdHealthz(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer ok.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer bad.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL + "/healthz"
	dead.Close() // connection refused

	c := &cli{}
	cfg := config.Default()
	if err := c.cmdHealthz([]string{"-url", ok.URL + "/healthz"}, cfg); err != nil {
		t.Errorf("healthy server: want nil, got %v", err)
	}
	if err := c.cmdHealthz([]string{"-addr", ok.Listener.Addr().String()}, cfg); err != nil {
		t.Errorf("healthy server via -addr: want nil, got %v", err)
	}
	if err := c.cmdHealthz([]string{"-url", bad.URL + "/healthz"}, cfg); err == nil {
		t.Error("503 server: want error")
	}
	if err := c.cmdHealthz([]string{"-url", deadURL}, cfg); err == nil {
		t.Error("refused connection: want error")
	}
	if err := c.cmdHealthz([]string{"-url", ok.URL + "/nope"}, cfg); err == nil {
		t.Error("404: want error")
	}
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, ok.URL+"/healthz", http.StatusFound)
	}))
	defer redir.Close()
	if err := c.cmdHealthz([]string{"-url", redir.URL + "/healthz"}, cfg); err == nil {
		t.Error("redirect to a healthy server: want error")
	}
}
