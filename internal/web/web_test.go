package web

import (
	"crypto/sha512"
	"encoding/base64"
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
