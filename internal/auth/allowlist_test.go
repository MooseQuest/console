package auth

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestValidatePattern(t *testing.T) {
	ok := []string{"a", "a.b", "a.b.*", "claude.*.heartbeat", "a-b_c:d", "a.*.*", "claude.machine-a.*", strings.Repeat("a", 253)}
	for _, p := range ok {
		if err := ValidatePattern(p); err != nil {
			t.Errorf("ValidatePattern(%q) = %v, want nil", clipUTF8(p, 20), err)
		}
	}
	bad := map[string]string{
		"bare star": "*", "empty": "", "dot": ".", "trailing dot": "a.", "leading dot": ".a", "empty segment": "a..b",
		"prefix star": "a*", "segment prefix star": "a.b*", "double star": "**", "double star segment": "a.**",
		"leading wildcard": "*.a", "all wildcards": "*.*", "space": "a b", "tab": "a\tb", "nul": "a\x00b",
		"question": "a?", "bracket": "a[", "close bracket": "a]", "brace": "a{", "close brace": "a}", "backslash": "a\\",
		"comma": "a,b", "invalid utf8": "a\xffb", "too long": strings.Repeat("a", 254), "newline": "a\nb",
		"unicode space": "a\u00a0b", "mid star mixed": "a.*b.c",
	}
	for name, p := range bad {
		if err := ValidatePattern(p); err == nil {
			t.Errorf("%s: ValidatePattern(%q) = nil, want error", name, clipUTF8(p, 20))
		}
	}
}

func TestMatch(t *testing.T) {
	cases := []struct {
		name     string
		patterns []string
		key      string
		want     bool
	}{
		{"exact hit", []string{"a.b"}, "a.b", true},
		{"exact miss", []string{"a.b"}, "a.c", false},
		{"exact is not a prefix", []string{"a.b"}, "a.b.c", false},
		{"case differs", []string{"a.b"}, "A.b", false},
		{"trailing star one segment", []string{"a.b.*"}, "a.b.c", true},
		{"trailing star two segments", []string{"a.b.*"}, "a.b.c.d", true},
		{"trailing star needs a segment", []string{"a.b.*"}, "a.b", false},
		{"trailing star not a string prefix", []string{"a.b.*"}, "a.bc", false},
		{"trailing star empty remainder", []string{"a.b.*"}, "a.b.", false},
		{"trailing star empty inner remainder", []string{"a.b.*"}, "a.b.c..d", false},
		{"trailing star other prefix", []string{"a.b.*"}, "a.x.c", false},
		{"mid star one segment", []string{"claude.*.heartbeat"}, "claude.machine-a.heartbeat", true},
		{"mid star not two segments", []string{"claude.*.heartbeat"}, "claude.machine-a.x.heartbeat", false},
		{"mid star not zero segments", []string{"claude.*.heartbeat"}, "claude.heartbeat", false},
		{"mid star empty segment", []string{"claude.*.heartbeat"}, "claude..heartbeat", false},
		{"mid star wrong tail", []string{"claude.*.heartbeat"}, "claude.machine-a.sessions", false},
		{"collector namespace sessions", []string{"claude.machine-a.*"}, "claude.machine-a.sessions", true},
		{"collector namespace heartbeat", []string{"claude.machine-a.*"}, "claude.machine-a.heartbeat", true},
		{"collector other machine", []string{"claude.machine-a.*"}, "claude.machine-b.sessions", false},
		{"collector namespace itself", []string{"claude.machine-a.*"}, "claude.machine-a", false},
		{"collector sibling prefix", []string{"claude.machine-a.*"}, "claude.machine-ab.sessions", false},
		{"multi pattern second matches", []string{"x.y", "claude.machine-a.*"}, "claude.machine-a.sessions", true},
		{"multi pattern none match", []string{"x.y", "z.*"}, "claude.machine-a.sessions", false},
		{"empty list", nil, "a.b", false},
		{"empty key", []string{"a"}, "", false},
		{"empty segment key vs exact", []string{"a.b"}, "a..b", false},
		{"invalid pattern never matches", []string{"*"}, "anything", false},
	}
	for _, c := range cases {
		if got := MatchAny(c.patterns, c.key); got != c.want {
			t.Errorf("%s: MatchAny(%v, %q) = %v, want %v", c.name, c.patterns, c.key, got, c.want)
		}
	}
}

func TestNormalizePatterns(t *testing.T) {
	got, err := NormalizePatterns([]string{"b.*", "a.x", "b.*", "a.x"})
	if err != nil || !reflect.DeepEqual(got, []string{"a.x", "b.*"}) {
		t.Fatalf("dedupe+sort = %v, %v", got, err)
	}
	for _, in := range [][]string{nil, {}} {
		got, err := NormalizePatterns(in)
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("NormalizePatterns(%v) = %#v, %v; want empty non-nil", in, got, err)
		}
	}

	// The first bad pattern fails the whole list and the error names its index.
	_, err = NormalizePatterns([]string{"a.b", "c.d", "e*", "*"})
	if err == nil || !strings.HasPrefix(err.Error(), `ingest_allow[2]: "e*": `) {
		t.Fatalf("error = %v, want index 2 and the pattern", err)
	}
	// The echoed pattern is clipped.
	_, err = NormalizePatterns([]string{strings.Repeat("a", 400)})
	if err == nil || len(err.Error()) > 300 {
		t.Fatalf("long pattern error = %v (len %d)", err, len(err.Error()))
	}

	// The cap counts distinct patterns: 32 pass (also with duplicates), 33 fail.
	var many []string
	for i := 0; i < MaxPatterns; i++ {
		many = append(many, "a.b"+strings.Repeat("c", i))
	}
	if got, err := NormalizePatterns(append(many, many...)); err != nil || len(got) != MaxPatterns {
		t.Fatalf("32 distinct (doubled) = %d, %v", len(got), err)
	}
	if _, err := NormalizePatterns(append(many, "z.z")); err == nil {
		t.Fatal("33 distinct patterns accepted")
	}
}

func TestMayIngest(t *testing.T) {
	list := []string{"claude.machine-a.*"}
	other := []string{"claude.machine-b.*"}
	const key = "claude.machine-a.sessions"
	cases := []struct {
		name  string
		p     Principal
		allow bool
	}{
		{"ingest empty list denies", Principal{Scope: Ingest, KeyID: "k"}, false},
		{"ingest matching list allows", Principal{Scope: Ingest, KeyID: "k", IngestAllow: list}, true},
		{"ingest non-matching list denies", Principal{Scope: Ingest, KeyID: "k", IngestAllow: other}, false},
		{"write empty list allows", Principal{Scope: Write, KeyID: "k"}, true},
		{"write matching list allows", Principal{Scope: Write, KeyID: "k", IngestAllow: list}, true},
		{"write non-matching list denies", Principal{Scope: Write, KeyID: "k", IngestAllow: other}, false},
		{"admin empty list allows", Principal{Scope: Admin, KeyID: "k"}, true},
		{"admin matching list allows", Principal{Scope: Admin, KeyID: "k", IngestAllow: list}, true},
		{"admin non-matching list denies", Principal{Scope: Admin, KeyID: "k", IngestAllow: other}, false},
		{"env write token allows", Principal{Scope: Write}, true},
		{"env admin token allows", Principal{Scope: Admin}, true},
		{"ingest without key id denies", Principal{Scope: Ingest}, false},
		{"ingest without key id denies even with a list", Principal{Scope: Ingest, IngestAllow: list}, false},
	}
	for _, c := range cases {
		err := c.p.MayIngest(key)
		if c.allow && err != nil {
			t.Errorf("%s: %v, want allowed", c.name, err)
		}
		if !c.allow && !errors.Is(err, ErrIngestNotAllowed) {
			t.Errorf("%s: %v, want ErrIngestNotAllowed", c.name, err)
		}
	}
}
