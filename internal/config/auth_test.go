package config

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func clearAuthEnv(t *testing.T) {
	t.Helper()
	for _, s := range []string{"ADMIN", "WRITE", "READ", "EVAL"} {
		t.Setenv("CONSOLE_"+s+"_TOKENS", "")
		t.Setenv("CONSOLE_"+s+"_TOKENS_FILE", "")
	}
	t.Setenv("CONSOLE_AUTH", "")
	t.Setenv("CONSOLE_CLIENT_IP_HEADER", "")
	t.Setenv("CONSOLE_TRUSTED_ORIGINS", "")
}

func TestAuthDefaults(t *testing.T) {
	clearAuthEnv(t)
	c := FromEnv()
	if c.AuthMode != AuthAuto || c.AuthEnabled() || c.Validate() != nil {
		t.Fatalf("default: %+v", c)
	}
}

func TestAuthModeValidation(t *testing.T) {
	clearAuthEnv(t)
	t.Setenv("CONSOLE_AUTH", "Disabled")
	if c := FromEnv(); c.AuthMode != AuthDisabled || c.Validate() != nil {
		t.Fatalf("disabled: %+v", c)
	}
	t.Setenv("CONSOLE_AUTH", "off")
	err := FromEnv().Validate()
	if err == nil || !strings.Contains(err.Error(), "CONSOLE_AUTH") {
		t.Fatalf("want CONSOLE_AUTH error, got %v", err)
	}
}

func TestTokensFromEnv(t *testing.T) {
	clearAuthEnv(t)
	t.Setenv("CONSOLE_ADMIN_TOKENS", " a1 , ,a2,, a3 ")
	t.Setenv("CONSOLE_EVAL_TOKENS", "e1")
	c := FromEnv()
	if !reflect.DeepEqual(c.Tokens.Admin, []string{"a1", "a2", "a3"}) || !reflect.DeepEqual(c.Tokens.Eval, []string{"e1"}) {
		t.Fatalf("tokens: %#v", c.Tokens)
	}
	if !c.AuthEnabled() {
		t.Fatal("auth should be enabled with tokens")
	}
	t.Setenv("CONSOLE_AUTH", "disabled")
	if FromEnv().AuthEnabled() {
		t.Fatal("CONSOLE_AUTH=disabled must disable auth")
	}
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTokensFromFile(t *testing.T) {
	clearAuthEnv(t)
	t.Setenv("CONSOLE_WRITE_TOKENS_FILE", writeFile(t, "# rotation\n\n  w1  \r\nw2\n   # indented comment\nw#3\n"))
	c := FromEnv()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"w1", "w2", "w#3"}; !reflect.DeepEqual(c.Tokens.Write, want) {
		t.Fatalf("got %#v want %v", c.Tokens.Write, want)
	}
}

func TestTokensEnvAndFileConflict(t *testing.T) {
	clearAuthEnv(t)
	t.Setenv("CONSOLE_READ_TOKENS", "r1")
	t.Setenv("CONSOLE_READ_TOKENS_FILE", writeFile(t, "r2\n"))
	err := FromEnv().Validate()
	if err == nil || !strings.Contains(err.Error(), "CONSOLE_READ_TOKENS") || strings.Contains(err.Error(), "r1") {
		t.Fatalf("want conflict error without token values, got %v", err)
	}
}

func TestTokensFileMissing(t *testing.T) {
	clearAuthEnv(t)
	t.Setenv("CONSOLE_ADMIN_TOKENS_FILE", filepath.Join(t.TempDir(), "nope"))
	if err := FromEnv().Validate(); err == nil || !strings.Contains(err.Error(), "CONSOLE_ADMIN_TOKENS_FILE") {
		t.Fatalf("want file error, got %v", err)
	}
}

func TestTokensNeverRendered(t *testing.T) {
	clearAuthEnv(t)
	const secret = "csk_supersecretvalue"
	t.Setenv("CONSOLE_ADMIN_TOKENS", secret)
	c := FromEnv()
	for _, out := range []string{
		fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c),
		fmt.Sprintf("%s", c.Tokens), c.Tokens.LogValue().String(),
		slog.GroupValue(slog.Any("cfg", c.Tokens)).String(),
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("token leaked in %q", out)
		}
	}
}

func TestProxySettings(t *testing.T) {
	clearAuthEnv(t)
	if c := FromEnv(); c.ClientIPHeader != "" || len(c.TrustedOrigins) != 0 || c.Validate() != nil {
		t.Fatalf("defaults must be off and valid: %+v", c)
	}
	t.Setenv("CONSOLE_CLIENT_IP_HEADER", " X-Forwarded-For ")
	t.Setenv("CONSOLE_TRUSTED_ORIGINS", "https://console.example.com, http://localhost:8080")
	c := FromEnv()
	if c.ClientIPHeader != "X-Forwarded-For" || !reflect.DeepEqual(c.TrustedOrigins,
		[]string{"https://console.example.com", "http://localhost:8080"}) {
		t.Fatalf("parsed: %q %q", c.ClientIPHeader, c.TrustedOrigins)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid settings rejected: %v", err)
	}
	t.Setenv("CONSOLE_CLIENT_IP_HEADER", "Bad Header")
	if err := FromEnv().Validate(); err == nil || !strings.Contains(err.Error(), "CONSOLE_CLIENT_IP_HEADER") {
		t.Fatalf("want header error, got %v", err)
	}
	t.Setenv("CONSOLE_CLIENT_IP_HEADER", "")
	for _, bad := range []string{"console.example.com", "https://console.example.com/path", "ftp://x"} {
		t.Setenv("CONSOLE_TRUSTED_ORIGINS", bad)
		if err := FromEnv().Validate(); err == nil || !strings.Contains(err.Error(), "CONSOLE_TRUSTED_ORIGINS") {
			t.Errorf("%q: want origin error, got %v", bad, err)
		}
	}
}

// Origins are compared as exact strings, so other spellings of the same origin
// must be stored in the form browsers send.
func TestTrustedOriginsNormalized(t *testing.T) {
	for in, want := range map[string]string{
		"https://console.example.com/":     "https://console.example.com",
		"HTTPS://Console.Example.com":      "https://console.example.com",
		"https://console.example.com:443":  "https://console.example.com",
		"http://console.example.com:80/":   "http://console.example.com",
		"https://console.example.com:8443": "https://console.example.com:8443",
		"http://console.example.com:443":   "http://console.example.com:443",
		"http://[::1]:8080":                "http://[::1]:8080",
	} {
		t.Setenv("CONSOLE_TRUSTED_ORIGINS", in)
		c := FromEnv()
		if err := c.Validate(); err != nil {
			t.Errorf("%q rejected: %v", in, err)
		}
		if len(c.TrustedOrigins) != 1 || c.TrustedOrigins[0] != want {
			t.Errorf("%q = %q, want %q", in, c.TrustedOrigins, want)
		}
		if err := http.NewCrossOriginProtection().AddTrustedOrigin(c.TrustedOrigins[0]); err != nil {
			t.Errorf("%q not accepted by net/http: %v", in, err)
		}
	}
}
