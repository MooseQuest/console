package cli

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/moosequest/console/internal/config"
)

func authCfg(addr, metrics, mode string, admin ...string) config.Config {
	c := config.Default()
	c.Addr, c.MetricsAddr, c.AuthMode = addr, metrics, mode
	c.Tokens.Admin = admin
	return c
}

// TestCheckExposureMetricsListener: a non-loopback CONSOLE_METRICS_ADDR only
// counts as exposure when metrics are actually enabled.
func TestCheckExposureMetricsListener(t *testing.T) {
	cfg := authCfg("127.0.0.1:8080", ":9090", "auto")
	cfg.Metrics = false
	if err := checkExposure(cfg); err != nil {
		t.Errorf("Metrics=false, non-loopback metrics addr, no auth: want accepted, got %v", err)
	}
	cfg.Metrics = true
	err := checkExposure(cfg)
	if err == nil {
		t.Fatal("Metrics=true, non-loopback metrics addr, no auth: want refused")
	}
	if !strings.Contains(err.Error(), "CONSOLE_METRICS_ADDR") {
		t.Errorf("error %q must name CONSOLE_METRICS_ADDR", err)
	}
}

func TestCheckExposure(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.Config
		wantErr bool
		warn    bool
	}{
		{"loopback open", authCfg("127.0.0.1:8080", "", "auto"), false, false},
		{"localhost open", authCfg("localhost:8080", "", "auto"), false, false},
		{"all-interfaces no auth", authCfg(":8080", "", "auto"), true, false},
		{"0.0.0.0 no auth", authCfg("0.0.0.0:8080", "", "auto"), true, false},
		{"non-loopback with token", authCfg(":8080", "", "auto", "tok"), false, false},
		{"non-loopback disabled warns", authCfg(":8080", "", "disabled"), false, true},
		{"disabled overrides tokens, warns", authCfg(":8080", "", "disabled", "tok"), false, true},
		{"loopback disabled quiet", authCfg("127.0.0.1:8080", "", "disabled"), false, false},
		{"metrics non-loopback no auth", authCfg("127.0.0.1:8080", ":9090", "auto"), true, false},
		{"metrics non-loopback with token", authCfg("127.0.0.1:8080", ":9090", "auto", "tok"), false, false},
		{"metrics loopback ok", authCfg("127.0.0.1:8080", "127.0.0.1:9090", "auto"), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(old)

			err := checkExposure(tc.cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				for _, want := range []string{"CONSOLE_ADMIN_TOKENS", "CONSOLE_AUTH=disabled"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q must name %q", err, want)
					}
				}
			}
			if got := strings.Contains(buf.String(), "level=WARN"); got != tc.warn {
				t.Errorf("warn = %v, want %v (log %q)", got, tc.warn, buf.String())
			}
		})
	}
}

// TestServeRejectsBadAuditRetention: an invalid CONSOLE_AUDIT_RETENTION_DAYS
// stops startup with an error naming the variable, before anything listens.
func TestServeRejectsBadAuditRetention(t *testing.T) {
	for _, v := range []string{"-5", "abc"} {
		t.Setenv("CONSOLE_AUDIT_RETENTION_DAYS", v)
		c := &cli{}
		err := c.cmdServe([]string{"-addr", "127.0.0.1:0", "-db", ""}, config.FromEnv())
		if err == nil || !strings.Contains(err.Error(), "CONSOLE_AUDIT_RETENTION_DAYS") {
			t.Fatalf("%q: want retention error, got %v", v, err)
		}
	}
}

func TestDisplayDBRedactsCredentials(t *testing.T) {
	const secret = "s3cr3t-Pa55"
	cases := []struct{ in, want string }{
		{"", ":memory:"},
		{"/var/lib/console/console.db", "/var/lib/console/console.db"},
		{"file:console.db?_pragma=busy_timeout(5000)", "file:console.db?_pragma=busy_timeout(5000)"},
		{"postgres://console:" + secret + "@db.internal:5432/console?sslmode=require", "postgres://console:xxxxx@db.internal:5432/console?sslmode=require"},
		{"postgres://console@db.internal/console", "postgres://console@db.internal/console"},
		{"postgres://db.internal/console?user=console&password=" + secret, "postgres://db.internal/console?password=xxxxx&user=console"},
		{"host=db.internal user=console password=" + secret + " dbname=console", "host=db.internal user=console password=xxxxx dbname=console"},
		{"host=db.internal password='" + secret + " x' dbname=console", "host=db.internal password=xxxxx dbname=console"},
		{"host=db.internal PASSWORD = " + secret, "host=db.internal PASSWORD = xxxxx"},
	}
	for _, c := range cases {
		got := displayDB(c.in)
		if got != c.want {
			t.Errorf("displayDB(%q) = %q, want %q", c.in, got, c.want)
		}
		if strings.Contains(got, secret) {
			t.Errorf("displayDB(%q) leaks the password: %q", c.in, got)
		}
	}
}
