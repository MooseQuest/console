package ntfy

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moosequest/console/internal/core"
)

func ev(t core.EventType) core.Event {
	return core.Event{Type: t, Title: "Component api changed", Message: "details", Component: "api", At: time.Unix(1_700_000_000, 0).UTC()}
}

func TestNotify_PriorityAndFields(t *testing.T) {
	cases := []struct {
		typ  core.EventType
		prio float64
		tag  string
	}{
		{core.EventComponentDown, 5, "rotating_light"},
		{core.EventComponentDegraded, 4, "warning"},
		{core.EventComponentRecovered, 3, "white_check_mark"},
		{core.EventFlagChanged, 2, "triangular_flag_on_post"},
	}
	for _, c := range cases {
		t.Run(string(c.typ), func(t *testing.T) {
			var got map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("method = %s", r.Method)
				}
				_ = json.NewDecoder(r.Body).Decode(&got)
			}))
			defer srv.Close()
			if err := New(srv.URL+"/", "ops-alerts").Notify(context.Background(), ev(c.typ)); err != nil {
				t.Fatal(err)
			}
			if got["topic"] != "ops-alerts" || got["title"] != "Component api changed" || got["message"] != "details" {
				t.Errorf("payload = %v", got)
			}
			if got["priority"] != c.prio {
				t.Errorf("priority = %v, want %v", got["priority"], c.prio)
			}
			tags, _ := got["tags"].([]any)
			if len(tags) == 0 || tags[0] != c.tag {
				t.Errorf("tags = %v, want first %s", tags, c.tag)
			}
		})
	}
}

func TestNotify_BearerToken(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { auth = r.Header.Get("Authorization") }))
	defer srv.Close()
	if err := New(srv.URL, "t", WithToken("tk_example")).Notify(context.Background(), ev(core.EventComponentDown)); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer tk_example" {
		t.Errorf("Authorization = %q", auth)
	}
	if err := New(srv.URL, "t").Notify(context.Background(), ev(core.EventComponentDown)); err != nil || auth != "" {
		t.Errorf("no token: err=%v auth=%q", err, auth)
	}
}

func TestNotify_ErrorsDoNotLeakToken(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()
	err := New(srv.URL, "t", WithToken("tk_secret")).Notify(context.Background(), ev(core.EventComponentDown))
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "tk_secret") || strings.Contains(logs.String(), "tk_secret") {
		t.Error("token leaked")
	}
	srv.Close()
	err = New(srv.URL, "t", WithToken("tk_secret")).Notify(context.Background(), ev(core.EventComponentDown))
	if err == nil || strings.Contains(err.Error(), "tk_secret") {
		t.Errorf("connection error = %v", err)
	}
}

func TestNotify_RequiresConfig(t *testing.T) {
	if err := New("", "t").Notify(context.Background(), ev(core.EventComponentDown)); err == nil {
		t.Error("want error without server")
	}
	if err := New("http://x", "").Notify(context.Background(), ev(core.EventComponentDown)); err == nil {
		t.Error("want error without topic")
	}
}

func TestReadTokenFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tok")
	if err := os.WriteFile(p, []byte("  tk_example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := ReadTokenFile(p); err != nil || tok != "tk_example" {
		t.Errorf("tok=%q err=%v", tok, err)
	}
	empty := filepath.Join(dir, "empty")
	_ = os.WriteFile(empty, []byte("\n"), 0o600)
	if _, err := ReadTokenFile(empty); err == nil {
		t.Error("want error for empty file")
	}
	if _, err := ReadTokenFile(filepath.Join(dir, "missing")); err == nil {
		t.Error("want error for missing file")
	}
}
