package core

import (
	"errors"
	"testing"
)

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		"":                              "",
		"GET":                           "GET",
		"ops@example.com":               "ops@example.com",
		"https://h.test/p?a=1&b=%20#f":  "https://h.test/p?a=1&b=%20#f",
		"https://h.test/@user":          "https://h.test/@user",
		"https://user:pass@h.test/p":    "https://[set]@h.test/p",
		"https://tok@h.test":            "https://[set]@h.test",
		"https://u:p@ss@h.test:8443/":   "https://[set]@h.test:8443/",
		"https://h.test?token=abc&a=1":  "https://h.test?token=[set]&a=1",
		"https://h.test/?a=1&API_Key=x": "https://h.test/?a=1&API_Key=[set]",
		"https://h.test/?t%6Fken=x#f":   "https://h.test/?t%6Fken=[set]#f",
		"https://h.test/?token=":        "https://h.test/?token=",
		"https://h.test/#/a?token=x":    "https://h.test/#/a?token=x",
		"postgres://u:p@db:5432/x":      "postgres://[set]@db:5432/x",
		"https://user:pa/ss@h.test/":    "[set]",
		"https://user:pa#ss@h.test/":    "[set]",
	} {
		got := RedactURL(in)
		if got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", in, got, want)
		}
		if again := RedactURL(got); again != got {
			t.Errorf("RedactURL(%q) is not stable: %q", got, again)
		}
	}
}

func TestMergeURLCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, stored, in, want string
		invalid                bool
	}{
		{"round trip", "https://u:p@h.test/?token=t", "https://[set]@h.test/?token=[set]", "https://u:p@h.test/?token=t", false},
		{"malformed round trip", "https://u:p/x@h.test/", "[set]", "https://u:p/x@h.test/", false},
		{"new credentials", "https://u:p@h.test/", "https://u:new@h.test/", "https://u:new@h.test/", false},
		{"credentials removed", "https://u:p@h.test/", "https://h.test/", "https://h.test/", false},
		// The stored password must never follow the URL to another host.
		{"host changed", "https://u:p@h.test/", "https://[set]@evil.test/", "https://[set]@evil.test/", true},
		{"scheme changed", "https://u:p@h.test/", "http://[set]@h.test/", "http://[set]@h.test/", true},
		{"query kept, host changed", "https://h.test/?token=t", "https://evil.test/?token=[set]", "https://evil.test/?token=[set]", true},
		{"escaped placeholder", "https://h.test/?token=t", "https://evil.test/?token=%5Bset%5D", "https://evil.test/?token=%5Bset%5D", true},
		{"nothing stored", "", "https://[set]@h.test/", "https://[set]@h.test/", true},
	} {
		stored := map[string]string{"url": tc.stored}
		got := MergeSecretConfig(stored, map[string]string{"url": tc.in})
		if got["url"] != tc.want {
			t.Errorf("%s: merged %q, want %q", tc.name, got["url"], tc.want)
		}
		err := ValidateComponent(Component{Provider: "http", Config: got})
		if tc.invalid != errors.Is(err, ErrInvalid) {
			t.Errorf("%s: ValidateComponent = %v, want invalid %v", tc.name, err, tc.invalid)
		}
	}
}
