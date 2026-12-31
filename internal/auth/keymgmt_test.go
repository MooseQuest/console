package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseScope(t *testing.T) {
	for in, want := range map[string]Scope{"eval": Eval, " Read ": Read, "WRITE": Write, "admin": Admin, " Ingest ": Ingest} {
		if got, err := ParseScope(in); err != nil || got != want {
			t.Errorf("ParseScope(%q) = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "root", "adm"} {
		if _, err := ParseScope(in); err == nil {
			t.Errorf("ParseScope(%q) succeeded", in)
		}
	}
}

func TestCreateManagedKey(t *testing.T) {
	ctx := context.Background()
	ks := NewMemKeyStore()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	res, err := CreateManagedKey(ctx, ks, NewKey{Name: " bot ", Scope: Write, Principal: "p", RequestID: "r1", Ceiling: Admin, Now: now})
	if err != nil || res.AuditErr != nil {
		t.Fatalf("create: %v %v", err, res.AuditErr)
	}
	if res.Key.Name != "bot" || !strings.HasPrefix(res.Token, TokenPrefix) {
		t.Errorf("result = %+v", res)
	}
	got, err := ks.LookupKey(ctx, sha256.Sum256([]byte(res.Token)))
	if err != nil || got.ID != res.Key.ID {
		t.Errorf("token does not resolve to the stored key: %v", err)
	}
	evs, _ := ks.ListAudit(ctx, AuditFilter{})
	if len(evs) != 1 || evs[0].Principal != "p" || evs[0].RequestID != "r1" || evs[0].Target != res.Key.ID || !evs[0].At.Equal(now) {
		t.Errorf("audit = %+v", evs)
	}

	bad := []struct {
		name string
		n    NewKey
		want error
	}{
		{"no name", NewKey{Scope: Read, Now: now}, ErrInvalidKey},
		{"long name", NewKey{Name: strings.Repeat("x", MaxKeyNameLen+1), Scope: Read, Now: now}, ErrInvalidKey},
		{"no scope", NewKey{Name: "a", Now: now}, ErrInvalidKey},
		{"expiry now", NewKey{Name: "a", Scope: Read, ExpiresAt: now, Now: now}, ErrInvalidKey},
		{"ceiling", NewKey{Name: "a", Scope: Admin, Ceiling: Write, Now: now}, ErrScopeCeiling},
		{"duplicate", NewKey{Name: "bot", Scope: Read, Now: now}, ErrDuplicateName},
	}
	for _, c := range bad {
		if _, err := CreateManagedKey(ctx, ks, c.n); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if keys, _ := ks.ListKeys(ctx); len(keys) != 1 {
		t.Errorf("rejected requests stored %d keys", len(keys)-1)
	}
}

func TestRevokeManagedKey(t *testing.T) {
	ctx := context.Background()
	ks := NewMemKeyStore()
	now := time.Now().UTC()
	res, _ := CreateManagedKey(ctx, ks, NewKey{Name: "a", Scope: Read, Now: now})
	if aerr, err := RevokeManagedKey(ctx, ks, res.Key.ID, "p", "r2", now); err != nil || aerr != nil {
		t.Fatalf("revoke: %v %v", err, aerr)
	}
	if _, err := RevokeManagedKey(ctx, ks, res.Key.ID, "p", "", now); !errors.Is(err, ErrAlreadyRevoked) {
		t.Errorf("second revoke = %v", err)
	}
	if _, err := RevokeManagedKey(ctx, ks, "nope", "p", "", now); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown revoke = %v", err)
	}
	evs, _ := ks.ListAudit(ctx, AuditFilter{})
	if len(evs) != 2 {
		t.Fatalf("audit = %+v (failed revokes must not be audited)", evs)
	}
}

func TestCreateManagedKeyCeilingMatrix(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	all := []Scope{Eval, Read, Write, Admin, Ingest}
	for _, creator := range all {
		for _, want := range all {
			ks := NewMemKeyStore()
			_, err := CreateManagedKey(ctx, ks, NewKey{Name: "k", Scope: want, Ceiling: creator, Now: now})
			if allowed := creator.Allows(want); allowed != (err == nil) {
				t.Errorf("creator %s minting %s: err=%v, want allowed=%v", creator, want, err, allowed)
			}
			if err != nil && !errors.Is(err, ErrScopeCeiling) {
				t.Errorf("creator %s minting %s: err=%v, want ErrScopeCeiling", creator, want, err)
			}
		}
	}
	// Spot checks named in the design: write mints ingest; ingest mints no
	// write; and the ladder is unchanged.
	if !Write.Allows(Ingest) || Ingest.Allows(Write) || Read.Allows(Ingest) {
		t.Error("ceiling rules wrong for ingest")
	}
}

func TestIngestKeyAuditEvents(t *testing.T) {
	ctx := context.Background()
	ks := NewMemKeyStore()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	res, err := CreateManagedKey(ctx, ks, NewKey{Name: "collector", Scope: Ingest, Principal: "cli", Ceiling: Write, Now: now})
	if err != nil || res.AuditErr != nil {
		t.Fatalf("create: %v %v", err, res.AuditErr)
	}
	if res.Key.Scope != Ingest {
		t.Errorf("scope = %s", res.Key.Scope)
	}
	if auditErr, err := RevokeManagedKey(ctx, ks, res.Key.ID, "cli", "r2", now.Add(time.Hour)); err != nil || auditErr != nil {
		t.Fatalf("revoke: %v %v", err, auditErr)
	}
	evs, _ := ks.ListAudit(ctx, AuditFilter{})
	var actions []string
	for _, e := range evs {
		if e.Target == res.Key.ID {
			actions = append(actions, string(e.Action))
		}
	}
	if len(actions) != 2 {
		t.Fatalf("audit actions for ingest key = %v, want key.create and key.revoke", actions)
	}
	got := map[string]bool{actions[0]: true, actions[1]: true}
	if !got[string(ActionKeyCreate)] || !got[string(ActionKeyRevoke)] {
		t.Errorf("audit actions = %v", actions)
	}
	// The key authenticates as an ingest principal until revoked.
	c := NewChain(NewStatic(nil), ks)
	r := req("bearer " + res.Token)
	if _, err := c.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("revoked ingest key authenticated: %v", err)
	}
}

func TestCreateManagedKeyIngestAllow(t *testing.T) {
	ctx := context.Background()
	ks := NewMemKeyStore()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	res, err := CreateManagedKey(ctx, ks, NewKey{Name: "c", Scope: Ingest, Principal: "p", Now: now,
		IngestAllow: []string{"b.*", "a.x", "a.x"}})
	if err != nil || res.AuditErr != nil {
		t.Fatalf("create: %v %v", err, res.AuditErr)
	}
	if want := []string{"a.x", "b.*"}; !equalStrings(res.Key.IngestAllow, want) {
		t.Errorf("stored list = %v, want %v", res.Key.IngestAllow, want)
	}
	got, _ := ks.LookupKey(ctx, sha256.Sum256([]byte(res.Token)))
	if !equalStrings(got.IngestAllow, []string{"a.x", "b.*"}) {
		t.Errorf("persisted list = %v", got.IngestAllow)
	}
	evs, _ := ks.ListAudit(ctx, AuditFilter{})
	if len(evs) != 1 || evs[0].Action != ActionKeyCreate || evs[0].Detail != `{"ingest_allow":["a.x","b.*"]}` {
		t.Errorf("create audit = %+v", evs)
	}

	// No list: no detail.
	res2, _ := CreateManagedKey(ctx, ks, NewKey{Name: "w", Scope: Write, Principal: "p", Now: now})
	evs, _ = ks.ListAudit(ctx, AuditFilter{})
	for _, e := range evs {
		if e.Target == res2.Key.ID && e.Detail != "" {
			t.Errorf("no-list create has detail %q", e.Detail)
		}
	}

	// Rejections create nothing.
	n0, _ := ks.ListKeys(ctx)
	for name, nk := range map[string]NewKey{
		"bad pattern":    {Name: "x1", Scope: Ingest, Now: now, IngestAllow: []string{"ok.a", "*"}},
		"read with list": {Name: "x2", Scope: Read, Now: now, IngestAllow: []string{"a.b"}},
		"eval with list": {Name: "x3", Scope: Eval, Now: now, IngestAllow: []string{"a.b"}},
	} {
		if _, err := CreateManagedKey(ctx, ks, nk); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("%s: err = %v, want ErrInvalidKey", name, err)
		}
	}
	if n1, _ := ks.ListKeys(ctx); len(n1) != len(n0) {
		t.Errorf("rejected creates stored %d keys", len(n1)-len(n0))
	}
	// An empty list on read is fine.
	if _, err := CreateManagedKey(ctx, ks, NewKey{Name: "r", Scope: Read, Now: now, IngestAllow: []string{}}); err != nil {
		t.Errorf("read with empty list: %v", err)
	}
}

func TestSetManagedIngestAllow(t *testing.T) {
	ctx := context.Background()
	ks := NewMemKeyStore()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ing, _ := CreateManagedKey(ctx, ks, NewKey{Name: "ing", Scope: Ingest, Now: now})
	rd, _ := CreateManagedKey(ctx, ks, NewKey{Name: "rd", Scope: Read, Now: now})

	res, err := SetManagedIngestAllow(ctx, ks, ing.Key.ID, []string{"b.*", "a.x"}, "alice", "req-1", now)
	if err != nil || res.AuditErr != nil || len(res.Prev) != 0 || !equalStrings(res.Key.IngestAllow, []string{"a.x", "b.*"}) {
		t.Fatalf("set = %+v, %v", res, err)
	}
	res, err = SetManagedIngestAllow(ctx, ks, ing.Key.ID, []string{"c.d"}, "alice", "req-2", now.Add(time.Second))
	if err != nil || !equalStrings(res.Prev, []string{"a.x", "b.*"}) {
		t.Fatalf("replace = %+v, %v", res, err)
	}
	evs, _ := ks.ListAudit(ctx, AuditFilter{})
	if evs[0].Action != ActionKeyAllowSet || evs[0].Target != ing.Key.ID || evs[0].Principal != "alice" || evs[0].RequestID != "req-2" ||
		evs[0].Detail != `{"from":["a.x","b.*"],"to":["c.d"]}` {
		t.Errorf("audit = %+v", evs[0])
	}
	// Clearing records an empty "to", never null.
	if _, err := SetManagedIngestAllow(ctx, ks, ing.Key.ID, nil, "alice", "", now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	evs, _ = ks.ListAudit(ctx, AuditFilter{})
	if evs[0].Detail != `{"from":["c.d"],"to":[]}` {
		t.Errorf("clear audit detail = %q", evs[0].Detail)
	}

	if _, err := SetManagedIngestAllow(ctx, ks, "nope", []string{"a.b"}, "p", "", now); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown id: %v", err)
	}
	if _, err := SetManagedIngestAllow(ctx, ks, ing.Key.ID, []string{"*"}, "p", "", now); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("bad pattern: %v", err)
	}
	if _, err := SetManagedIngestAllow(ctx, ks, rd.Key.ID, []string{"a.b"}, "p", "", now); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("list on read key: %v", err)
	}
	if _, err := SetManagedIngestAllow(ctx, ks, rd.Key.ID, nil, "p", "", now); err != nil {
		t.Errorf("clearing an already-empty read key list: %v", err)
	}
	n := len(evs)
	_ = ks.RevokeKey(ctx, ing.Key.ID)
	if _, err := SetManagedIngestAllow(ctx, ks, ing.Key.ID, []string{"a.b"}, "p", "", now); !errors.Is(err, ErrAlreadyRevoked) {
		t.Errorf("revoked: %v", err)
	}
	// Failed calls audit nothing (the one successful read-key clear above adds one).
	if evs, _ := ks.ListAudit(ctx, AuditFilter{}); len(evs) != n+1 {
		t.Errorf("failed sets recorded audit events: %d -> %d", n, len(evs))
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
