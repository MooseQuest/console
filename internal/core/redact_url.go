package core

import (
	"fmt"
	"net/url"
	"strings"
)

// RedactURL returns v with any credentials in it replaced by SecretPlaceholder:
// the whole userinfo (a username alone can be a token) and the value of every
// query parameter whose name IsSecretConfigKey matches. Everything else is kept
// byte for byte, and a value that is not a URL is returned unchanged. A
// malformed URL that may hold credentials is replaced entirely. Redacting twice
// gives the same result as redacting once.
func RedactURL(v string) string {
	return mapURLCredentials(v, func(string) string { return SecretPlaceholder })
}

// mapURLCredentials returns v with each credential replaced by f(credential).
func mapURLCredentials(v string, f func(string) string) string {
	i := strings.Index(v, "://")
	if i < 0 {
		return v
	}
	scheme, rest := v[:i+3], v[i+3:]

	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	authority, tail := rest[:end], rest[end:]
	userinfo, host := "", authority
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		userinfo, host = authority[:at], authority[at+1:]
	}
	// An unescaped "/", "?" or "#" in a password ends the authority early, so
	// the credential cannot be located. Treat the whole value as one.
	if _, err := url.Parse(scheme + host + tail); err != nil && strings.Contains(v, "@") {
		return f(v)
	}
	if userinfo != "" {
		authority = f(userinfo) + "@" + host
	}

	path, query, ok := strings.Cut(tail, "?")
	if !ok || strings.Contains(path, "#") {
		return scheme + authority + tail
	}
	query, fragment, hasFragment := strings.Cut(query, "#")
	params := strings.Split(query, "&")
	for j, p := range params {
		name, value, _ := strings.Cut(p, "=")
		decoded, err := url.QueryUnescape(name)
		if err != nil {
			decoded = name
		}
		if value != "" && IsSecretConfigKey(decoded) {
			params[j] = name + "=" + f(value)
		}
	}
	out := scheme + authority + path + "?" + strings.Join(params, "&")
	if hasFragment {
		out += "#" + fragment
	}
	return out
}

// validateNoPlaceholder rejects a config whose non-secret values still hold
// SecretPlaceholder where a credential belongs. That happens when a client
// sends back a redacted URL with an edit: the stored credential is not copied
// into a URL that changed, because the new one may point at another host.
func validateNoPlaceholder(cfg map[string]string) error {
	for k, v := range cfg {
		if IsSecretConfigKey(k) {
			continue
		}
		found := v == SecretPlaceholder
		mapURLCredentials(v, func(c string) string {
			if d, err := url.PathUnescape(c); c == SecretPlaceholder || (err == nil && d == SecretPlaceholder) {
				found = true
			}
			return c
		})
		if found {
			return fmt.Errorf("%w: config.%s contains the placeholder %q instead of a credential; send the full value to change it", ErrInvalid, k, SecretPlaceholder)
		}
	}
	return nil
}
