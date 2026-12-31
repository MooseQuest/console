package auth

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Per-key ingest allow-lists (docs/design/auth.md section 5). A managed key may
// carry a list of key patterns; POST /api/ingest consults it for every record.
//
// Grammar. A pattern is 1..MaxPatternBytes bytes of valid UTF-8 split on "."
// into segments. Each segment is a literal or exactly "*". The first segment
// must be a literal, so a bare "*", "*.a" and "*.*" are rejected. Empty
// segments and segments that mix "*" with other characters ("a*", "**") are
// rejected, as are control characters, whitespace and the reserved set
// ? [ ] { } \ and comma (reserved so the grammar can grow).
//
// Matching is case-sensitive and byte-exact. A "*" before the last segment
// matches exactly one non-empty segment. A trailing "*" matches one or more
// further non-empty segments: "a.b.*" matches "a.b.c" and "a.b.c.d" but not
// "a.b", "a.bc" or "a.b.". There is no regex and no path.Match.

const (
	// MaxPatternBytes bounds one pattern, in bytes.
	MaxPatternBytes = 253
	// MaxPatterns bounds the number of patterns on one key.
	MaxPatterns = 32
	// patternEchoBytes clips the pattern echoed in a validation error.
	patternEchoBytes = 128
)

// ErrIngestNotAllowed is returned by Principal.MayIngest when the credential
// may not push the given key. It never says whether the key has a list.
var ErrIngestNotAllowed = errors.New("auth: key not permitted for this credential")

const reservedPatternChars = `?[]{}\,`

// ValidatePattern reports why p is not a valid allow-list pattern, or nil.
// The error text never includes p; NormalizePatterns adds the echo.
func ValidatePattern(p string) error {
	switch {
	case p == "":
		return errors.New("pattern is empty")
	case len(p) > MaxPatternBytes:
		return fmt.Errorf("pattern is longer than %d bytes", MaxPatternBytes)
	case !utf8.ValidString(p):
		return errors.New("pattern is not valid UTF-8")
	}
	for _, r := range p {
		switch {
		case unicode.IsControl(r):
			return errors.New("pattern contains a control character")
		case unicode.IsSpace(r):
			return errors.New("pattern contains whitespace")
		case strings.ContainsRune(reservedPatternChars, r):
			return fmt.Errorf("pattern contains the reserved character %q", r)
		}
	}
	segs := strings.Split(p, ".")
	for i, s := range segs {
		switch {
		case s == "":
			return errors.New("pattern has an empty segment")
		case s == "*":
			if i == 0 {
				return errors.New("the first segment must be a literal, not a wildcard")
			}
		case strings.Contains(s, "*"):
			return errors.New("a wildcard must be a whole segment")
		}
	}
	return nil
}

// NormalizePatterns validates every pattern and returns them deduplicated and
// sorted. The first invalid pattern fails the whole list with an error of the
// form `ingest_allow[2]: "a*": reason`; more than MaxPatterns distinct
// patterns is also an error. A nil or empty input returns an empty non-nil
// slice.
func NormalizePatterns(in []string) ([]string, error) {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for i, p := range in {
		if err := ValidatePattern(p); err != nil {
			return nil, fmt.Errorf("ingest_allow[%d]: %q: %w", i, clipUTF8(p, patternEchoBytes), err)
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if len(out) > MaxPatterns {
		return nil, fmt.Errorf("ingest_allow: at most %d patterns per key", MaxPatterns)
	}
	sort.Strings(out)
	return out, nil
}

// MatchAny reports whether key matches at least one of patterns. An empty list
// matches nothing. Patterns are assumed valid; an invalid one never matches.
func MatchAny(patterns []string, key string) bool {
	if key == "" {
		return false
	}
	ks := strings.Split(key, ".")
	for _, p := range patterns {
		if matchPattern(p, ks) {
			return true
		}
	}
	return false
}

func matchPattern(p string, key []string) bool {
	if ValidatePattern(p) != nil {
		return false
	}
	ps := strings.Split(p, ".")
	last := len(ps) - 1
	trailing := last > 0 && ps[last] == "*"
	if trailing {
		// At least one further segment after the literal prefix.
		if len(key) < len(ps) {
			return false
		}
	} else if len(key) != len(ps) {
		return false
	}
	for i, s := range ps {
		if trailing && i == last {
			for _, rest := range key[i:] {
				if rest == "" {
					return false
				}
			}
			return true
		}
		if s == "*" {
			if key[i] == "" {
				return false
			}
			continue
		}
		if s != key[i] {
			return false
		}
	}
	return true
}

// MayIngest reports whether the principal may push the component key via
// POST /api/ingest; it returns nil or ErrIngestNotAllowed. Rules, in order: a
// principal with no KeyID (an env-defined token) is allowed unless its scope
// is ingest (which cannot be configured, so that fails closed); an empty list
// allows everything except for an ingest key, which then denies every record;
// otherwise the key must match the list.
func (p Principal) MayIngest(key string) error {
	if p.KeyID == "" {
		if p.Scope == Ingest {
			return ErrIngestNotAllowed
		}
		return nil
	}
	if len(p.IngestAllow) == 0 {
		if p.Scope == Ingest {
			return ErrIngestNotAllowed
		}
		return nil
	}
	if MatchAny(p.IngestAllow, key) {
		return nil
	}
	return ErrIngestNotAllowed
}

// clipUTF8 truncates s to at most max bytes without splitting a rune.
func clipUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return s
}
