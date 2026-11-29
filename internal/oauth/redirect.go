package oauth

import (
	"net/url"
	"slices"
	"strings"
)

const (
	MaxRedirectURIs      = 10
	maxRedirectURILength = 512
)

// ValidateRedirectURI enforces OAuth 2.1 redirect URI rules: an explicit HTTPS
// URI or an HTTP loopback URI (127.0.0.1, ::1, localhost), with no userinfo and
// no fragment.
func ValidateRedirectURI(raw string) (string, error) {
	if raw == "" || len(raw) > maxRedirectURILength || strings.TrimSpace(raw) != raw {
		return "", ErrInvalidRedirectURI
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f || raw[i] == ' ' {
			return "", ErrInvalidRedirectURI
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Opaque != "" || u.User != nil || u.Fragment != "" || strings.Contains(raw, "#") {
		return "", ErrInvalidRedirectURI
	}
	host := u.Hostname()
	if host == "" {
		return "", ErrInvalidRedirectURI
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !isLoopbackHost(host) {
			return "", ErrInvalidRedirectURI
		}
	default:
		return "", ErrInvalidRedirectURI
	}
	return raw, nil
}

// ValidateRedirectURIs deduplicates (preserving order) and validates up to
// MaxRedirectURIs redirect URIs.
func ValidateRedirectURIs(uris []string) ([]string, error) {
	if len(uris) > MaxRedirectURIs {
		return nil, ErrInvalidRedirectURI
	}
	out := make([]string, 0, len(uris))
	for _, raw := range uris {
		checked, err := ValidateRedirectURI(raw)
		if err != nil {
			return nil, err
		}
		if slices.Contains(out, checked) {
			return nil, ErrInvalidRedirectURI
		}
		out = append(out, checked)
	}
	return out, nil
}

// MatchRedirectURI matches a requested redirect URI against registered URIs.
// Exact string matches always succeed; for RFC 8252 Section 7.3 loopback HTTP
// URIs registered without a port, any ephemeral port on the same loopback host,
// path and query matches.
func MatchRedirectURI(requested string, registered []string) bool {
	if _, err := ValidateRedirectURI(requested); err != nil {
		return false
	}
	if slices.Contains(registered, requested) {
		return true
	}
	reqURL, err := url.Parse(requested)
	if err != nil || !strings.EqualFold(reqURL.Scheme, "http") || !isLoopbackHost(reqURL.Hostname()) {
		return false
	}
	for _, candidate := range registered {
		regURL, err := url.Parse(candidate)
		if err != nil || !strings.EqualFold(regURL.Scheme, "http") || regURL.Port() != "" {
			continue
		}
		if strings.EqualFold(reqURL.Hostname(), regURL.Hostname()) &&
			reqURL.Path == regURL.Path && reqURL.RawQuery == regURL.RawQuery {
			return true
		}
	}
	return false
}

// RedirectHost returns a safe scheme://host[:port] display string for consent UI.
func RedirectHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
}
