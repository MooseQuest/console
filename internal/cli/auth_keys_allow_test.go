package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/moosequest/console/internal/auth"
)

func (h *harness) keyByName(name string) auth.Key {
	h.t.Helper()
	keys, err := h.ks.ListKeys(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	for _, k := range keys {
		if k.Name == name {
			return k
		}
	}
	h.t.Fatalf("no key %q", name)
	return auth.Key{}
}

func TestKeyCreateAllowFlag(t *testing.T) {
	h := newHarness(t)
	// Repeatable and comma-separated forms combine; the stored list is
	// normalized (deduplicated and sorted).
	out, err := h.run("key", "create", "collector-machine-a", "-scope", "ingest",
		"-allow", "claude.machine-a.*", "-allow", "job.nightly, job.hourly", "-allow", "job.nightly")
	if err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimSpace(out)
	k, err := h.ks.LookupKey(context.Background(), sha256.Sum256([]byte(tok)))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"claude.machine-a.*", "job.hourly", "job.nightly"}; !reflect.DeepEqual(k.IngestAllow, want) {
		t.Errorf("list = %v, want %v", k.IngestAllow, want)
	}
	if !strings.Contains(h.err.String(), "Ingest allow-list: claude.machine-a.*, job.hourly, job.nightly") {
		t.Errorf("notes = %q", h.err.String())
	}
	evs, _ := h.ks.ListAudit(context.Background(), auth.AuditFilter{})
	if len(evs) != 1 || evs[0].Detail != `{"ingest_allow":["claude.machine-a.*","job.hourly","job.nightly"]}` {
		t.Errorf("audit = %+v", evs)
	}

	// An ingest key with no list says it is denied everything.
	h.err.Reset()
	if _, err := h.run("key", "create", "bare", "-scope", "ingest"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.err.String(), "denied every record") {
		t.Errorf("no deny-all note: %q", h.err.String())
	}
}

func TestKeyCreateAllowErrors(t *testing.T) {
	h := newHarness(t)
	for name, args := range map[string][]string{
		"bare star":       {"-scope", "ingest", "-allow", "*"},
		"bad second":      {"-scope", "ingest", "-allow", "a.b", "-allow", "c*"},
		"bad in comma":    {"-scope", "ingest", "-allow", "a.b,*.c"},
		"empty value":     {"-scope", "ingest", "-allow", ""},
		"read with list":  {"-scope", "read", "-allow", "a.b"},
		"eval with list":  {"-scope", "eval", "-allow", "a.b"},
		"too many":        {"-scope", "ingest", "-allow", manyCSV(33)},
		"unknown subflag": {"-scope", "ingest", "-allows", "a.b"},
	} {
		_, err := h.run(append([]string{"key", "create", "x"}, args...)...)
		if !isUsage(err) {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
	if keys, _ := h.ks.ListKeys(context.Background()); len(keys) != 0 {
		t.Errorf("rejected creates stored %d keys", len(keys))
	}
	if evs, _ := h.ks.ListAudit(context.Background(), auth.AuditFilter{}); len(evs) != 0 {
		t.Errorf("rejected creates audited: %+v", evs)
	}
	// The error names the offending index.
	_, err := h.run("key", "create", "x", "-scope", "ingest", "-allow", "a.b", "-allow", "c*")
	if err == nil || !strings.Contains(err.Error(), "ingest_allow[1]") {
		t.Errorf("error = %v", err)
	}
}

func manyCSV(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "p" + strings.Repeat("x", i) + ".q"
	}
	return strings.Join(parts, ",")
}

func TestKeyAllowShowSetClear(t *testing.T) {
	h := newHarness(t)
	if _, err := h.run("key", "create", "collector", "-scope", "ingest"); err != nil {
		t.Fatal(err)
	}
	k := h.keyByName("collector")

	// No patterns prints the list: empty prints nothing to stdout.
	h.err.Reset()
	out, err := h.run("key", "allow", "collector")
	if err != nil || out != "" || !strings.Contains(h.err.String(), "no ingest allow-list") {
		t.Fatalf("show empty: %q %q %v", out, h.err.String(), err)
	}

	// Set by name, with comma and positional forms, replacing the whole list.
	out, err = h.run("key", "allow", "collector", "claude.machine-a.*", "job.nightly,job.hourly")
	if err != nil || !strings.Contains(out, "claude.machine-a.*, job.hourly, job.nightly") {
		t.Fatalf("set: %q %v", out, err)
	}
	if got := h.keyByName("collector").IngestAllow; !reflect.DeepEqual(got, []string{"claude.machine-a.*", "job.hourly", "job.nightly"}) {
		t.Errorf("stored = %v", got)
	}
	out, err = h.run("key", "allow", k.ID, "claude.machine-b.*") // by id; replaces, not merges
	if err != nil || !strings.Contains(out, "claude.machine-b.*") {
		t.Fatalf("replace by id: %q %v", out, err)
	}
	if got := h.keyByName("collector").IngestAllow; !reflect.DeepEqual(got, []string{"claude.machine-b.*"}) {
		t.Errorf("after replace = %v", got)
	}

	// Show: one pattern per line.
	out, err = h.run("key", "allow", "collector")
	if err != nil || out != "claude.machine-b.*\n" {
		t.Errorf("show = %q %v", out, err)
	}

	// Audit: from/to detail, actor cli.
	evs, _ := h.ks.ListAudit(context.Background(), auth.AuditFilter{})
	if len(evs) < 2 || evs[0].Action != auth.ActionKeyAllowSet || evs[0].Principal != "cli" || evs[0].Target != k.ID ||
		evs[0].Detail != `{"from":["claude.machine-a.*","job.hourly","job.nightly"],"to":["claude.machine-b.*"]}` {
		t.Errorf("audit = %+v", evs)
	}

	// -clear empties the list and warns that an ingest key is now deny-all.
	h.err.Reset()
	out, err = h.run("key", "allow", "collector", "-clear")
	if err != nil || !strings.Contains(out, "Cleared") || !strings.Contains(h.err.String(), "denied every ingest record") {
		t.Fatalf("clear: %q %q %v", out, h.err.String(), err)
	}
	if got := h.keyByName("collector").IngestAllow; len(got) != 0 {
		t.Errorf("after clear = %v", got)
	}
}

func TestKeyAllowErrors(t *testing.T) {
	h := newHarness(t)
	for _, a := range [][]string{
		{"-scope", "ingest"}, {"-scope", "read"},
	} {
		if _, err := h.run(append([]string{"key", "create", "k-" + a[1]}, a...)...); err != nil {
			t.Fatal(err)
		}
	}
	for name, args := range map[string][]string{
		"no ref":              {"key", "allow"},
		"flag as ref":         {"key", "allow", "-clear"},
		"bad pattern":         {"key", "allow", "k-ingest", "a.b", "*"},
		"clear with patterns": {"key", "allow", "k-ingest", "a.b", "-clear"},
		"unknown flag":        {"key", "allow", "k-ingest", "-nope"},
		"list on read key":    {"key", "allow", "k-read", "a.b"},
	} {
		if _, err := h.run(args...); !isUsage(err) {
			t.Errorf("%s: err = %v, want usage error", name, err)
		}
	}
	// Runtime (non-usage) failures.
	if _, err := h.run("key", "allow", "nope", "a.b"); err == nil || isUsage(err) || !strings.Contains(err.Error(), "no key") {
		t.Errorf("unknown key: %v", err)
	}
	if _, err := h.run("key", "revoke", "k-ingest"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.run("key", "allow", "k-ingest", "a.b"); err == nil || isUsage(err) || !strings.Contains(err.Error(), "revoked") {
		t.Errorf("revoked key: %v", err)
	}
	if got := h.keyByName("k-ingest").IngestAllow; len(got) != 0 {
		t.Errorf("rejected edits changed the list: %v", got)
	}
	// "--" lets a pattern start with a dash; "-clear" alone is the flag.
	if _, err := h.run("key", "create", "dashy", "-scope", "ingest"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.run("key", "allow", "dashy", "--", "-x.y"); err != nil {
		t.Fatal(err)
	}
	if got := h.keyByName("dashy").IngestAllow; !reflect.DeepEqual(got, []string{"-x.y"}) {
		t.Errorf("dash pattern = %v", got)
	}
}

func TestKeyListShowsAllow(t *testing.T) {
	h := newHarness(t)
	mk := func(args ...string) {
		t.Helper()
		if _, err := h.run(append([]string{"key", "create"}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	mk("listed", "-scope", "ingest", "-allow", "claude.machine-a.*", "-allow", "job.nightly")
	mk("bare", "-scope", "ingest")
	mk("writer", "-scope", "write")
	mk("limited", "-scope", "write", "-allow", "a.b")
	mk("reader", "-scope", "read")

	out, err := h.run("key", "list")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !strings.HasSuffix(strings.TrimSpace(lines[0]), "ALLOW") {
		t.Errorf("header = %q", lines[0])
	}
	want := map[string]string{
		"listed": "claude.machine-a.*,job.nightly", "bare": "(none: ingest denied)",
		"writer": "-", "limited": "a.b", "reader": "-",
	}
	for _, l := range lines[1:] {
		f := strings.Fields(l)
		name := f[0]
		cell := strings.Join(f[7:], " ") // after NAME ID SCOPE STATUS CREATED EXPIRES LAST USED
		if want[name] != cell {
			t.Errorf("%s ALLOW = %q, want %q (line %q)", name, cell, want[name], l)
		}
	}

	jout, err := h.run("key", "list", "-json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(jout), &rows); err != nil || len(rows) != 5 {
		t.Fatalf("json: %v %s", err, jout)
	}
	for _, r := range rows {
		v := string(r["ingest_allow"])
		if !strings.HasPrefix(v, "[") {
			t.Errorf("%s ingest_allow = %s, want an array", r["name"], v)
		}
	}
	// Audit list shows detail (table and JSON).
	if _, err := h.run("key", "allow", "bare", "a.b"); err != nil {
		t.Fatal(err)
	}
	aout, _ := h.run("audit", "list")
	if !strings.Contains(aout, "DETAIL") || !strings.Contains(aout, `{"from":[],"to":["a.b"]}`) {
		t.Errorf("audit table = %s", aout)
	}
	ajson, _ := h.run("audit", "list", "-json")
	if !strings.Contains(ajson, `"detail": "{\"from\":[],\"to\":[\"a.b\"]}"`) {
		t.Errorf("audit json = %s", ajson)
	}
}
