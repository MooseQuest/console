package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/moosequest/console/internal/auth"
)

// preAllowKeysSchema is api_keys and audit_events exactly as releases before
// the ingest allow-list created them (no ingest_allow, no detail), with a
// post-#146 ingest key, a write key and two audit rows.
const preAllowKeysSchema = `
CREATE TABLE api_keys (
	id           TEXT PRIMARY KEY,
	name         TEXT NOT NULL UNIQUE,
	digest       BLOB NOT NULL UNIQUE,
	scope        TEXT NOT NULL,
	created_at   TEXT NOT NULL,
	expires_at   TEXT,
	last_used_at TEXT,
	revoked_at   TEXT
);
CREATE TABLE audit_events (
	id         TEXT PRIMARY KEY,
	at         TEXT NOT NULL,
	principal  TEXT NOT NULL,
	action     TEXT NOT NULL,
	target     TEXT NOT NULL,
	request_id TEXT NOT NULL DEFAULT ''
);
INSERT INTO api_keys (id, name, digest, scope, created_at) VALUES
	('k-ingest', 'old-collector', x'0102030405060708091011121314151617181920212223242526272829303132', 'ingest', '2026-01-02T03:04:05.000000000Z'),
	('k-write',  'old-writer',    x'1102030405060708091011121314151617181920212223242526272829303132', 'write',  '2026-01-02T03:04:06.000000000Z');
INSERT INTO audit_events (id, at, principal, action, target, request_id) VALUES
	('e1', '2026-01-02T03:04:05.000000000Z', 'cli', 'key.create', 'k-ingest', 'r1'),
	('e2', '2026-01-02T03:04:06.000000000Z', 'cli', 'key.create', 'k-write', '');
`

// TestMigrateAPIKeysAddsIngestAllow upgrades a database from before the
// allow-list. It runs against a checks table that already has observed_at
// (#147) and one that lacks it, so the two additive migrations are shown to be
// independent of each other.
func TestMigrateAPIKeysAddsIngestAllow(t *testing.T) {
	variants := map[string]string{
		"checks without observed_at": post146ChecksSchema,
		"checks with observed_at": post146ChecksSchema + `
ALTER TABLE checks ADD COLUMN observed_at TEXT;`,
	}
	for name, checks := range variants {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dsn := filepath.Join(t.TempDir(), "pre-allow.db")
			raw, err := sql.Open("sqlite", dsn)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, preAllowKeysSchema+checks); err != nil {
				t.Fatalf("seed: %v", err)
			}
			raw.Close()

			// Open twice: the migration must be idempotent.
			for i := 0; i < 2; i++ {
				s, err := Open(ctx, dsn)
				if err != nil {
					t.Fatalf("Open #%d: %v", i, err)
				}
				keys, err := s.ListKeys(ctx)
				if err != nil || len(keys) != 2 {
					t.Fatalf("ListKeys #%d: %v %v", i, keys, err)
				}
				for _, k := range keys {
					want := []string{}
					if i == 1 && k.ID == "k-ingest" {
						want = []string{"claude.machine-a.*"} // set after the first open
					}
					if k.IngestAllow == nil || !reflect.DeepEqual(k.IngestAllow, want) {
						t.Errorf("#%d: key %s list = %#v, want %#v", i, k.ID, k.IngestAllow, want)
					}
				}
				evs, err := s.ListAudit(ctx, auth.AuditFilter{})
				if err != nil || len(evs) != 2 {
					t.Fatalf("ListAudit #%d: %v %v", i, evs, err)
				}
				for _, e := range evs {
					if e.Detail != "" {
						t.Errorf("#%d: old audit row %s detail = %q", i, e.ID, e.Detail)
					}
				}
				// The old ingest key can be given a list after the upgrade.
				if i == 0 {
					if _, err := s.SetIngestAllow(ctx, "k-ingest", []string{"claude.machine-a.*"}); err != nil {
						t.Fatal(err)
					}
				}
				s.Close()
			}

			raw, err = sql.Open("sqlite", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			assertColumns(t, raw, "api_keys", "ingest_allow")
			assertColumns(t, raw, "audit_events", "detail")
			assertChecksColumns(t, raw, "vals", "unit", "observed_at")

			// The edit survived the second open, and the stored form is JSON.
			var enc string
			if err := raw.QueryRowContext(ctx, `SELECT ingest_allow FROM api_keys WHERE id = 'k-ingest'`).Scan(&enc); err != nil || enc != `["claude.machine-a.*"]` {
				t.Fatalf("stored list = %q, %v", enc, err)
			}
			var other string
			if err := raw.QueryRowContext(ctx, `SELECT ingest_allow FROM api_keys WHERE id = 'k-write'`).Scan(&other); err != nil || other != `[]` {
				t.Fatalf("untouched key list = %q, %v", other, err)
			}

			// An older binary names its columns and omits the new ones: its
			// inserts must still work and read back as an empty list / detail.
			if _, err := raw.ExecContext(ctx,
				`INSERT INTO api_keys (id, name, digest, scope, created_at) VALUES ('k-old', 'older-binary', x'2102030405060708091011121314151617181920212223242526272829303132', 'ingest', '2026-02-01T00:00:00.000000000Z')`); err != nil {
				t.Fatalf("older-binary key insert: %v", err)
			}
			if _, err := raw.ExecContext(ctx,
				`INSERT INTO audit_events (id, at, principal, action, target, request_id) VALUES ('e3', '2026-02-01T00:00:00.000000000Z', 'cli', 'key.revoke', 'k-old', '')`); err != nil {
				t.Fatalf("older-binary audit insert: %v", err)
			}
			s, err := Open(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			keys, _ := s.ListKeys(ctx)
			for _, k := range keys {
				if k.ID == "k-old" && (k.IngestAllow == nil || len(k.IngestAllow) != 0) {
					t.Errorf("older-binary key list = %#v", k.IngestAllow)
				}
			}
		})
	}
}

func assertColumns(t *testing.T, db *sql.DB, table string, want ...string) {
	t.Helper()
	for _, c := range want {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, c).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s.%s present %d times (err %v), want once", table, c, n, err)
		}
	}
}

// TestAddedColumnsAreAppendedInOrder pins the migration order: the allow-list
// entries come after the checks entries, which keep their original order.
func TestAddedColumnsAreAppendedInOrder(t *testing.T) {
	s := newStore(t)
	var cols []string
	rows, err := s.rdb.Query(`SELECT name FROM pragma_table_info('api_keys')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		cols = append(cols, n)
	}
	want := []string{"id", "name", "digest", "scope", "created_at", "expires_at", "last_used_at", "revoked_at", "ingest_allow"}
	if !reflect.DeepEqual(cols, want) {
		t.Errorf("api_keys columns = %v, want %v", cols, want)
	}
}

// TestMalformedStoredAllowFailsClosed: a corrupt stored list matches nothing,
// whatever the key's scope, and an empty column reads as an empty list.
func TestMalformedStoredAllowFailsClosed(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	keys := []auth.Key{
		{ID: "k1", Name: "c", Digest: sha256.Sum256([]byte("t1")), Scope: auth.Ingest, CreatedAt: kt0, IngestAllow: []string{"a.b"}},
		{ID: "k2", Name: "w", Digest: sha256.Sum256([]byte("t2")), Scope: auth.Write, CreatedAt: kt0, IngestAllow: []string{"a.b"}},
		{ID: "k3", Name: "a", Digest: sha256.Sum256([]byte("t3")), Scope: auth.Admin, CreatedAt: kt0, IngestAllow: []string{"a.b"}},
	}
	for _, k := range keys {
		if err := s.CreateKey(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range keys {
		for _, bad := range []string{`not json`, `null`, `{"a":1}`, `"a.b"`, `[5]`, `["a.b",5]`} {
			if _, err := s.db.ExecContext(ctx, `UPDATE api_keys SET ingest_allow = ? WHERE id = ?`, bad, k.ID); err != nil {
				t.Fatal(err)
			}
			got, err := s.LookupKey(ctx, k.Digest)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.IngestAllow, []string{unreadableAllow}) {
				t.Fatalf("%s: stored %q read as %#v; want the unreadable marker", k.Scope, bad, got.IngestAllow)
			}
			p := auth.Principal{Scope: got.Scope, KeyID: got.ID, IngestAllow: got.IngestAllow}
			for _, rk := range []string{"a.b", "x.y", unreadableAllow} {
				if p.MayIngest(rk) == nil {
					t.Errorf("%s: stored %q: ingest of %q allowed", k.Scope, bad, rk)
				}
			}
		}
		for _, empty := range []string{``, `  `, `[]`} {
			if _, err := s.db.ExecContext(ctx, `UPDATE api_keys SET ingest_allow = ? WHERE id = ?`, empty, k.ID); err != nil {
				t.Fatal(err)
			}
			got, err := s.LookupKey(ctx, k.Digest)
			if err != nil || got.IngestAllow == nil || len(got.IngestAllow) != 0 {
				t.Fatalf("%s: stored %q read as %#v, %v; want empty list", k.Scope, empty, got.IngestAllow, err)
			}
		}
	}
}
