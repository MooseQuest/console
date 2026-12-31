package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/moosequest/console/internal/auth"
)

// usageError marks a command-line usage mistake. Main exits 2 for these and 1
// for runtime failures.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return &usageError{fmt.Sprintf(format, a...)} }

// authEnv carries what the key and audit subcommands need beyond the argument
// list, so tests can substitute a store, clock and retention.
type authEnv struct {
	// Keys opens the key store. It is only called by key and audit commands,
	// after their arguments validate.
	Keys func() (auth.KeyStore, error)
	// RetentionDays is the configured CONSOLE_AUDIT_RETENTION_DAYS (0 = forever).
	RetentionDays int
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Err receives human-oriented notes (never the token); nil discards them.
	Err io.Writer
}

func (e authEnv) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e authEnv) note(format string, a ...any) {
	if e.Err != nil {
		fmt.Fprintf(e.Err, format, a...)
	}
}

// cliPrincipal is the audit principal recorded for CLI-driven actions.
const cliPrincipal = "cli"

const errNoKeyStore = "managed keys are unavailable: this storage backend has no key store; use the CONSOLE_*_TOKENS environment variables instead"

const authKeyUsage = `Manage stored API keys.

Usage:
  console auth key create <name> -scope eval|read|write|admin|ingest [-expires-in 90d] [-allow pattern]...
  console auth key list [-json]
  console auth key revoke <id|name>
  console auth key allow <id|name> [pattern ...|-clear]

create prints the new token to stdout exactly once; only its SHA-256 digest is
stored. list never shows digests. revoke and allow resolve their argument as a
key id first, then as a name. Durations accept Go syntax (36h) or whole days
(90d).

-allow sets the key's ingest allow-list: the component keys it may push through
POST /api/ingest. Repeat the flag or separate patterns with commas. A pattern
is dot-separated literals; a "*" segment matches one segment, and a trailing
"*" matches one or more (claude.machine-a.* covers claude.machine-a.sessions).
The first segment must be a literal. An ingest key with an empty list is denied
every record; a write or admin key with an empty list is unrestricted.

allow replaces the whole list. With no patterns it prints the current list;
-clear sets it empty. Put patterns after the key; use -- before a pattern that
starts with a dash.

The CLI and a running server must share the same SQLite file: revocation then
applies on the server's next request.
`

const authAuditUsage = `Inspect and prune the key audit trail.

Usage:
  console auth audit list [-since 7d] [-limit N] [-json]
  console auth audit prune [-older-than 90d | -all]

prune with no flag uses CONSOLE_AUDIT_RETENTION_DAYS (and errors if that is 0,
keep forever). -older-than 0 is refused unless -all; -all deletes every event
and cannot be combined with a positive -older-than. Pruning records an
audit.prune event whose target is the number of events deleted.
`

// parseDuration parses a Go duration or a whole-day form such as "90d".
func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q (use e.g. 36h or 90d)", s)
		}
		// Reject day counts whose duration would overflow int64 nanoseconds
		// (it would wrap to an arbitrary, possibly positive, value).
		const maxDays = int64(math.MaxInt64 / (24 * time.Hour))
		if days > maxDays || days < -maxDays {
			return 0, fmt.Errorf("invalid duration %q: too large", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (use e.g. 36h or 90d)", s)
	}
	return d, nil
}

// newFlagSet returns a quiet FlagSet; parse failures become usage errors.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseFlags parses args; help reports whether -h/--help was requested.
func parseFlags(fs *flag.FlagSet, args []string) (help bool, err error) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return false, usagef("%s: %v", fs.Name(), err)
	}
	return false, nil
}

func isHelp(a string) bool { return a == "-h" || a == "--help" || a == "help" }

func runAuthKey(ctx context.Context, args []string, out io.Writer, env authEnv) error {
	if len(args) == 0 || isHelp(args[0]) {
		fmt.Fprint(out, authKeyUsage)
		return nil
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "create":
		return keyCreate(ctx, rest, out, env)
	case "revoke":
		return keyRevoke(ctx, rest, out, env)
	case "list", "ls":
		return keyList(ctx, rest, out, env)
	case "allow":
		return keyAllow(ctx, rest, out, env)
	}
	return usagef("unknown auth key subcommand %q (run \"console auth key help\")", sub)
}

func openKeys(env authEnv) (auth.KeyStore, error) {
	if env.Keys == nil {
		return nil, errors.New(errNoKeyStore)
	}
	ks, err := env.Keys()
	if err != nil {
		return nil, err
	}
	if ks == nil {
		return nil, errors.New(errNoKeyStore)
	}
	return ks, nil
}

func keyCreate(ctx context.Context, args []string, out io.Writer, env authEnv) error {
	name, rest := leadingArg(args)
	fs := newFlagSet("auth key create")
	scopeS := fs.String("scope", "", "key scope: eval, read, write, admin or ingest (required)")
	expS := fs.String("expires-in", "", "optional lifetime, e.g. 90d or 36h")
	var allowFlag patternList
	fs.Var(&allowFlag, "allow", "ingest allow-list pattern (repeatable, comma-separated also accepted)")
	help, err := parseFlags(fs, rest)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(out, authKeyUsage)
		return nil
	}
	if name == "" || fs.NArg() != 0 {
		return usagef("usage: console auth key create <name> -scope eval|read|write|admin|ingest [-expires-in 90d] [-allow pattern]...")
	}
	if *scopeS == "" {
		return usagef("auth key create: -scope is required (eval, read, write, admin or ingest)")
	}
	scope, err := auth.ParseScope(*scopeS)
	if err != nil {
		return usagef("%v", err)
	}
	now := env.now()
	var expires time.Time
	if *expS != "" {
		d, err := parseDuration(*expS)
		if err != nil {
			return usagef("%v", err)
		}
		if d <= 0 {
			return usagef("-expires-in must be positive")
		}
		expires = now.Add(d)
	}
	// Validate the list before touching the store so a bad pattern creates
	// nothing and is a usage error.
	if _, err := auth.NormalizePatterns(allowFlag); err != nil {
		return usagef("%v", err)
	}
	ks, err := openKeys(env)
	if err != nil {
		return err
	}
	res, err := auth.CreateManagedKey(ctx, ks, auth.NewKey{Name: name, Scope: scope, ExpiresAt: expires, Principal: cliPrincipal, Now: now, IngestAllow: allowFlag})
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrDuplicateName):
			return fmt.Errorf("a key named %q already exists", name)
		case errors.Is(err, auth.ErrInvalidKey):
			return usagef("%v", err)
		}
		return fmt.Errorf("create key: %w", err)
	}
	// The key exists from here on, so the token is always shown even if the
	// audit write fails; that failure is then reported.
	id, auditErr := res.Key.ID, res.AuditErr
	fmt.Fprintln(out, res.Token)
	env.note("Created key %q (id %s, scope %s)", name, id, scope)
	if !expires.IsZero() {
		env.note(", expires %s", expires.Format(time.RFC3339))
	}
	env.note(".\nThis token is shown only once; store it now.\n")
	switch {
	case len(res.Key.IngestAllow) > 0:
		env.note("Ingest allow-list: %s\n", strings.Join(res.Key.IngestAllow, ", "))
	case scope == auth.Ingest:
		env.note("Note: an ingest key with no allow-list is denied every record; run: console auth key allow %s <pattern>\n", id)
	}
	if auditErr != nil {
		return fmt.Errorf("key created, but recording the audit event failed: %w", auditErr)
	}
	return nil
}

func keyRevoke(ctx context.Context, args []string, out io.Writer, env authEnv) error {
	if len(args) == 1 && isHelp(args[0]) {
		fmt.Fprint(out, authKeyUsage)
		return nil
	}
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return usagef("usage: console auth key revoke <id|name>")
	}
	ks, err := openKeys(env)
	if err != nil {
		return err
	}
	keys, err := ks.ListKeys(ctx)
	if err != nil {
		return fmt.Errorf("list keys: %w", err)
	}
	ref := args[0]
	var found *auth.Key
	for i := range keys {
		if keys[i].ID == ref {
			found = &keys[i]
			break
		}
	}
	if found == nil {
		for i := range keys {
			if keys[i].Name == ref {
				found = &keys[i]
				break
			}
		}
	}
	if found == nil {
		return fmt.Errorf("no key with id or name %q", ref)
	}
	auditErr, err := auth.RevokeManagedKey(ctx, ks, found.ID, cliPrincipal, "", env.now())
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrAlreadyRevoked):
			return fmt.Errorf("key %q is already revoked", found.Name)
		case errors.Is(err, auth.ErrNotFound):
			return fmt.Errorf("no key with id or name %q", ref)
		}
		return fmt.Errorf("revoke key: %w", err)
	}
	if auditErr != nil {
		return fmt.Errorf("key revoked, but recording the audit event failed: %w", auditErr)
	}
	fmt.Fprintf(out, "Revoked key %q (id %s).\n", found.Name, found.ID)
	return nil
}

// patternList is a repeatable -allow flag; each value may hold several
// comma-separated patterns.
type patternList []string

func (p *patternList) String() string { return strings.Join(*p, ",") }

func (p *patternList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		*p = append(*p, strings.TrimSpace(part))
	}
	return nil
}

// findKey resolves ref as a key id first, then as a name.
func findKey(keys []auth.Key, ref string) *auth.Key {
	for i := range keys {
		if keys[i].ID == ref {
			return &keys[i]
		}
	}
	for i := range keys {
		if keys[i].Name == ref {
			return &keys[i]
		}
	}
	return nil
}

// keyAllow implements "auth key allow <id|name> [pattern ...|-clear]".
func keyAllow(ctx context.Context, args []string, out io.Writer, env authEnv) error {
	const usage = "usage: console auth key allow <id|name> [pattern ...|-clear]"
	if len(args) == 1 && isHelp(args[0]) {
		fmt.Fprint(out, authKeyUsage)
		return nil
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usagef("%s", usage)
	}
	ref := args[0]
	var (
		raw        patternList
		clearList  bool
		patternsOn bool // after "--", every argument is a pattern
	)
	for _, a := range args[1:] {
		switch {
		case patternsOn:
			_ = raw.Set(a)
		case a == "--":
			patternsOn = true
		case a == "-clear" || a == "--clear":
			clearList = true
		case a == "-h" || a == "--help":
			fmt.Fprint(out, authKeyUsage)
			return nil
		case strings.HasPrefix(a, "-"):
			return usagef("auth key allow: unknown flag %q (use -- before a pattern that starts with a dash)", a)
		default:
			_ = raw.Set(a)
		}
	}
	if clearList && len(raw) > 0 {
		return usagef("auth key allow: -clear cannot be combined with patterns")
	}
	patterns, err := auth.NormalizePatterns(raw)
	if err != nil {
		return usagef("%v", err)
	}
	ks, err := openKeys(env)
	if err != nil {
		return err
	}
	keys, err := ks.ListKeys(ctx)
	if err != nil {
		return fmt.Errorf("list keys: %w", err)
	}
	found := findKey(keys, ref)
	if found == nil {
		return fmt.Errorf("no key with id or name %q", ref)
	}
	if len(raw) == 0 && !clearList {
		// Show the current list, one pattern per line.
		for _, p := range found.IngestAllow {
			fmt.Fprintln(out, p)
		}
		if len(found.IngestAllow) == 0 {
			env.note("Key %q has no ingest allow-list.\n", found.Name)
		}
		return nil
	}
	res, err := auth.SetManagedIngestAllow(ctx, ks, found.ID, patterns, cliPrincipal, "", env.now())
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrAlreadyRevoked):
			return fmt.Errorf("key %q is revoked", found.Name)
		case errors.Is(err, auth.ErrNotFound):
			return fmt.Errorf("no key with id or name %q", ref)
		case errors.Is(err, auth.ErrInvalidKey):
			return usagef("%s", strings.TrimPrefix(err.Error(), auth.ErrInvalidKey.Error()+": "))
		}
		return fmt.Errorf("set ingest allow-list: %w", err)
	}
	if res.AuditErr != nil {
		return fmt.Errorf("allow-list set, but recording the audit event failed: %w", res.AuditErr)
	}
	if len(patterns) == 0 {
		fmt.Fprintf(out, "Cleared the ingest allow-list of key %q (id %s).\n", found.Name, found.ID)
		if found.Scope == auth.Ingest {
			env.note("This key is now denied every ingest record.\n")
		}
		return nil
	}
	fmt.Fprintf(out, "Set the ingest allow-list of key %q (id %s): %s\n", found.Name, found.ID, strings.Join(patterns, ", "))
	return nil
}

// allowCell renders the ALLOW column of "auth key list".
func allowCell(k auth.Key) string {
	switch {
	case len(k.IngestAllow) > 0:
		return strings.Join(k.IngestAllow, ",")
	case k.Scope == auth.Ingest:
		return "(none: ingest denied)"
	}
	return "-"
}

// rfc3339 renders t in UTC, or "-" when unset.
func rfc3339(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

// jsonTime renders t as RFC3339 UTC, or nil (JSON null) when unset.
func jsonTime(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func keyStatus(k auth.Key, now time.Time) string {
	switch {
	case k.Revoked():
		return "revoked"
	case k.Expired(now):
		return "expired"
	}
	return "active"
}

func keyList(ctx context.Context, args []string, out io.Writer, env authEnv) error {
	fs := newFlagSet("auth key list")
	asJSON := fs.Bool("json", false, "emit JSON")
	help, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(out, authKeyUsage)
		return nil
	}
	if fs.NArg() != 0 {
		return usagef("usage: console auth key list [-json]")
	}
	ks, err := openKeys(env)
	if err != nil {
		return err
	}
	keys, err := ks.ListKeys(ctx)
	if err != nil {
		return fmt.Errorf("list keys: %w", err)
	}
	now := env.now()
	if *asJSON {
		type row struct {
			ID         string  `json:"id"`
			Name       string  `json:"name"`
			Scope      string  `json:"scope"`
			Status     string  `json:"status"`
			CreatedAt  *string `json:"created_at"`
			ExpiresAt  *string `json:"expires_at"`
			LastUsedAt *string `json:"last_used_at"`
			RevokedAt  *string `json:"revoked_at"`
			// IngestAllow is always an array.
			IngestAllow []string `json:"ingest_allow"`
		}
		rows := make([]row, 0, len(keys))
		for _, k := range keys {
			rows = append(rows, row{k.ID, k.Name, k.Scope.String(), keyStatus(k, now),
				jsonTime(k.CreatedAt), jsonTime(k.ExpiresAt), jsonTime(k.LastUsedAt), jsonTime(k.RevokedAt),
				append([]string{}, k.IngestAllow...)})
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tSCOPE\tSTATUS\tCREATED\tEXPIRES\tLAST USED\tALLOW")
	for _, k := range keys {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", k.Name, k.ID, k.Scope, keyStatus(k, now),
			rfc3339(k.CreatedAt), rfc3339(k.ExpiresAt), rfc3339(k.LastUsedAt), allowCell(k))
	}
	return tw.Flush()
}

func runAuthAudit(ctx context.Context, args []string, out io.Writer, env authEnv) error {
	if len(args) == 0 || isHelp(args[0]) {
		fmt.Fprint(out, authAuditUsage)
		return nil
	}
	switch args[0] {
	case "list", "ls":
		return auditList(ctx, args[1:], out, env)
	case "prune":
		return auditPrune(ctx, args[1:], out, env)
	}
	return usagef("unknown auth audit subcommand %q (run \"console auth audit help\")", args[0])
}

func auditList(ctx context.Context, args []string, out io.Writer, env authEnv) error {
	fs := newFlagSet("auth audit list")
	sinceS := fs.String("since", "", "only events newer than this long ago, e.g. 7d")
	limit := fs.Int("limit", 0, "maximum events (0 = no limit)")
	asJSON := fs.Bool("json", false, "emit JSON")
	help, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(out, authAuditUsage)
		return nil
	}
	if fs.NArg() != 0 {
		return usagef("usage: console auth audit list [-since 7d] [-limit N] [-json]")
	}
	if *limit < 0 {
		return usagef("-limit must not be negative")
	}
	f := auth.AuditFilter{Limit: *limit}
	if *sinceS != "" {
		d, err := parseDuration(*sinceS)
		if err != nil {
			return usagef("%v", err)
		}
		if d < 0 {
			return usagef("-since must not be negative")
		}
		f.Since = env.now().Add(-d)
	}
	ks, err := openKeys(env)
	if err != nil {
		return err
	}
	evs, err := ks.ListAudit(ctx, f)
	if err != nil {
		return fmt.Errorf("list audit: %w", err)
	}
	if *asJSON {
		type row struct {
			ID        string  `json:"id"`
			At        *string `json:"at"`
			Principal string  `json:"principal"`
			Action    string  `json:"action"`
			Target    string  `json:"target"`
			Detail    string  `json:"detail"`
		}
		rows := make([]row, 0, len(evs))
		for _, e := range evs {
			rows = append(rows, row{e.ID, jsonTime(e.At), e.Principal, e.Action, e.Target, e.Detail})
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tPRINCIPAL\tACTION\tTARGET\tDETAIL")
	for _, e := range evs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", rfc3339(e.At), e.Principal, e.Action, e.Target, e.Detail)
	}
	return tw.Flush()
}

func auditPrune(ctx context.Context, args []string, out io.Writer, env authEnv) error {
	fs := newFlagSet("auth audit prune")
	olderS := fs.String("older-than", "", "delete events older than this, e.g. 90d")
	all := fs.Bool("all", false, "delete every audit event")
	help, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if help {
		fmt.Fprint(out, authAuditUsage)
		return nil
	}
	if fs.NArg() != 0 {
		return usagef("usage: console auth audit prune [-older-than 90d | -all]")
	}
	now := env.now()
	var cutoff time.Time
	switch {
	case *olderS != "":
		d, err := parseDuration(*olderS)
		if err != nil {
			return usagef("%v", err)
		}
		switch {
		case d < 0:
			return usagef("-older-than must not be negative")
		case d == 0 && !*all:
			return usagef("-older-than 0 would delete every event; pass -all to confirm")
		case d > 0 && *all:
			return usagef("-all cannot be combined with a positive -older-than")
		}
		cutoff = now.Add(-d)
	case *all:
		cutoff = now
	default:
		if env.RetentionDays <= 0 {
			return usagef("audit retention is 0 (keep forever), so there is no default: pass -older-than <duration> or -all")
		}
		cutoff = now.Add(-time.Duration(env.RetentionDays) * 24 * time.Hour)
	}
	ks, err := openKeys(env)
	if err != nil {
		return err
	}
	n, err := ks.PruneAudit(ctx, cutoff)
	if err != nil {
		return fmt.Errorf("prune audit: %w", err)
	}
	id, err := auth.NewID()
	if err != nil {
		return err
	}
	// Stamp after the delete so the audit.prune event itself survives -all.
	ev := auth.Event{ID: id, At: env.now(), Principal: cliPrincipal, Action: auth.ActionAuditPrune, Target: strconv.Itoa(n)}
	if err := ks.AppendAudit(ctx, ev); err != nil {
		return fmt.Errorf("pruned %d events, but recording the audit event failed: %w", n, err)
	}
	fmt.Fprintf(out, "Pruned %d audit events older than %s.\n", n, cutoff.Format(time.RFC3339))
	return nil
}
