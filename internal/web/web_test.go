package web

import (
	"crypto/sha512"
	"encoding/base64"
	"html/template"
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// TestScriptsAreEmbedded checks that every script a template loads is served
// from the embedded assets, and that any integrity hash matches the file. A
// stale hash would make browsers refuse the script.
func TestScriptsAreEmbedded(t *testing.T) {
	names, err := fs.Glob(Templates, "templates/*.html")
	if err != nil {
		t.Fatal(err)
	}
	script := regexp.MustCompile(`<script\b[^>]*>`)
	attr := func(tag, name string) string {
		m := regexp.MustCompile(`\s` + name + `="([^"]*)"`).FindStringSubmatch(tag)
		if m == nil {
			return ""
		}
		return m[1]
	}
	htmx := false
	for _, name := range names {
		b, err := fs.ReadFile(Templates, name)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range script.FindAllString(string(b), -1) {
			src := attr(tag, "src")
			if !strings.HasPrefix(src, "/static/") {
				t.Errorf("%s: %s is not served from /static/", name, tag)
				continue
			}
			file, err := fs.ReadFile(Static, strings.TrimPrefix(src, "/"))
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			integrity := attr(tag, "integrity")
			if strings.Contains(src, "htmx") {
				htmx = true
				if integrity == "" {
					t.Errorf("%s: htmx has no integrity hash", name)
				}
			}
			sum := sha512.Sum384(file)
			if want := "sha384-" + base64.StdEncoding.EncodeToString(sum[:]); integrity != "" && integrity != want {
				t.Errorf("%s: %s integrity = %s, want %s", name, src, integrity, want)
			}
		}
	}
	if !htmx {
		t.Error("no template loads htmx")
	}
}

// TestSessionsTemplate checks that sessions.html parses with the layout, defines
// the templates the server renders, loads no inline script and carries no
// style attribute or hx-on (the strict CSP).
func TestSessionsTemplate(t *testing.T) {
	tpl, err := template.ParseFS(Templates, "templates/base.html", "templates/sessions.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sessions", "sessions-fragment", "session-group", "need-table"} {
		if tpl.Lookup(name) == nil {
			t.Errorf("template %q is not defined", name)
		}
	}
	raw, err := fs.ReadFile(Templates, "templates/sessions.html")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if regexp.MustCompile(`\sstyle=|hx-on|javascript:`).MatchString(src) {
		t.Error("sessions.html has a style attribute, hx-on or a javascript: URL")
	}
	for _, m := range regexp.MustCompile(`(?s)<script\b[^>]*>(.*?)</script>`).FindAllStringSubmatch(src, -1) {
		if strings.TrimSpace(m[1]) != "" {
			t.Errorf("inline script: %q", m[0])
		}
	}
	base, err := fs.ReadFile(Templates, "templates/base.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(base), `<a href="/sessions"`) || !strings.Contains(string(base), `aria-current="page"`) {
		t.Error("base.html has no Sessions nav link with aria-current")
	}
}

// TestSessionsCSS checks the Sessions rules are in console.css.
func TestSessionsCSS(t *testing.T) {
	b, err := fs.ReadFile(Static, "static/console.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(b)
	for _, want := range []string{
		".cell-trunc {", ".group.sess th:nth-child(1)", ".group.need th:nth-child(4)", ".jump {", ".cap-note {",
		".sessions-stack {", "#session-groups { overflow-x: auto;", "#session-groups .group { min-width: 600px; }",
		"#refresh-alert:not(:empty) ~ #session-groups .refresh-lost",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("console.css lacks %q", want)
		}
	}
	if strings.Contains(css, "mockup") {
		t.Error("console.css mentions a mockup")
	}
}
