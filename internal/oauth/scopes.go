package oauth

import (
	"errors"
	"slices"
	"strings"
)

const (
	ScopeRead  = "mcp.read"
	ScopeWrite = "mcp.write"
	Resource   = "/mcp"

	GrantAuthorizationCode = "authorization_code"
	GrantRefreshToken      = "refresh_token"
	GrantClientCredentials = "client_credentials"

	AuthMethodNone              = "none"
	AuthMethodClientSecretBasic = "client_secret_basic"
	AuthMethodClientSecretPost  = "client_secret_post"
)

var (
	supportedScopes      = []string{ScopeRead, ScopeWrite}
	supportedGrants      = []string{GrantAuthorizationCode, GrantRefreshToken, GrantClientCredentials}
	supportedAuthMethods = []string{AuthMethodNone, AuthMethodClientSecretBasic, AuthMethodClientSecretPost}
)

// SupportedScopes returns the OAuth scopes Core offers, in their canonical
// order. The returned slice is independent of the package's own.
func SupportedScopes() []string { return slices.Clone(supportedScopes) }

// SupportedGrants returns the grant types advertised by Core's authorization server.
func SupportedGrants() []string { return slices.Clone(supportedGrants) }

// SupportedAuthMethods returns the token endpoint client auth methods Core supports.
func SupportedAuthMethods() []string { return slices.Clone(supportedAuthMethods) }

// ParseScope parses an OAuth scope field. An omitted or blank field means the
// client's own scopes, not every supported scope.
func ParseScope(field string) []string {
	scopes := strings.Fields(field)
	if len(scopes) == 0 {
		return nil
	}
	return scopes
}

// ClientScopes validates a client's configured scopes. Nil selects the
// default, mcp.read. Unknown, empty and duplicate scopes are refused.
func ClientScopes(scopes []string) ([]string, error) {
	if scopes == nil {
		return []string{ScopeRead}, nil
	}
	if len(scopes) == 0 {
		return nil, ErrInvalidScope
	}
	return canonicalScopes(scopes)
}

// RequestedScopes intersects a token or authorization request with allowed scopes.
// Nil means all allowed scopes; it never widens them.
func RequestedScopes(requested, allowed []string) ([]string, error) {
	if requested == nil {
		return canonicalScopes(allowed)
	}
	wanted, err := canonicalScopes(requested)
	if err != nil {
		return nil, err
	}
	for _, scope := range wanted {
		if !slices.Contains(allowed, scope) {
			return nil, ErrInvalidScope
		}
	}
	return wanted, nil
}

func canonicalScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return nil, ErrInvalidScope
	}
	out := make([]string, 0, len(supportedScopes))
	for _, candidate := range supportedScopes {
		if slices.Contains(scopes, candidate) {
			out = append(out, candidate)
		}
	}
	if len(out) != len(scopes) {
		return nil, ErrInvalidScope
	}
	return out, nil
}

// ScopeString is the form OAuth token responses and challenges carry.
func ScopeString(scopes []string) string { return strings.Join(scopes, " ") }

// HasScope reports whether an OAuth token carries scope.
func HasScope(scopes []string, scope string) bool { return slices.Contains(scopes, scope) }

var (
	// ErrInvalidClient deliberately covers unknown, revoked, suspended and bad
	// secret alike, so token responses do not disclose which one occurred.
	ErrInvalidClient = errors.New("invalid_client")
	// ErrInvalidGrant covers an unknown/expired/replayed code or refresh token,
	// bad PKCE verifier, mismatched redirect URI, or wrong resource.
	ErrInvalidGrant = errors.New("invalid_grant")
	// ErrInvalidScope covers an unknown or non-subset scope request.
	ErrInvalidScope = errors.New("invalid_scope")
	// ErrInvalidToken deliberately covers malformed, expired, revoked and
	// otherwise unusable access tokens alike.
	ErrInvalidToken = errors.New("invalid_token")
	// ErrInvalidRequest covers malformed OAuth 2.1 request parameters (e.g. missing PKCE).
	ErrInvalidRequest = errors.New("invalid_request")
	// ErrUnauthorizedClient covers a client not configured for the requested grant.
	ErrUnauthorizedClient = errors.New("unauthorized_client")
	// ErrUnsupportedResponseType covers response_type values other than "code".
	ErrUnsupportedResponseType = errors.New("unsupported_response_type")
	// ErrInvalidClientMetadata covers malformed RFC 7591 dynamic registration fields.
	ErrInvalidClientMetadata = errors.New("invalid_client_metadata")
	// ErrInvalidRedirectURI covers missing, insecure, or unregistered redirect URIs.
	ErrInvalidRedirectURI = errors.New("invalid_redirect_uri")
	// ErrAccessDenied covers authorization denial or an unowned bound agent.
	ErrAccessDenied = errors.New("access_denied")
)
