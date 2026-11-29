package oauth

import "strings"

// CanonicalIssuer normalizes the configured public Core origin. PUBLIC_URL is
// trusted configuration, never a request's Host or forwarded headers.
func CanonicalIssuer(publicURL string) string { return strings.TrimRight(publicURL, "/") }

func AuthorizationEndpoint(issuer string) string {
	return CanonicalIssuer(issuer) + "/oauth/authorize"
}
func TokenEndpoint(issuer string) string { return CanonicalIssuer(issuer) + "/v1/oauth/token" }
func RegistrationEndpoint(issuer string) string {
	return CanonicalIssuer(issuer) + "/v1/oauth/register"
}
func RevocationEndpoint(issuer string) string { return CanonicalIssuer(issuer) + "/v1/oauth/revoke" }
func ResourceURL(issuer string) string        { return CanonicalIssuer(issuer) + Resource }
func ProtectedResourceMetadataURL(issuer string) string {
	return CanonicalIssuer(issuer) + "/.well-known/oauth-protected-resource"
}

// AuthorizationServerMetadata is RFC 8414 metadata advertising OAuth 2.1
// Authorization Code + PKCE S256, Refresh Token, Client Credentials, and
// Dynamic Client Registration for /mcp.
type AuthorizationServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	RevocationEndpoint                string   `json:"revocation_endpoint"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	ScopesSupported                   []string `json:"scopes_supported"`
}

func NewAuthorizationServerMetadata(issuer string) AuthorizationServerMetadata {
	issuer = CanonicalIssuer(issuer)
	return AuthorizationServerMetadata{
		Issuer:                            issuer,
		AuthorizationEndpoint:             AuthorizationEndpoint(issuer),
		TokenEndpoint:                     TokenEndpoint(issuer),
		RegistrationEndpoint:              RegistrationEndpoint(issuer),
		RevocationEndpoint:                RevocationEndpoint(issuer),
		ResponseTypesSupported:            []string{"code"},
		GrantTypesSupported:               SupportedGrants(),
		TokenEndpointAuthMethodsSupported: SupportedAuthMethods(),
		CodeChallengeMethodsSupported:     []string{"S256"},
		ScopesSupported:                   SupportedScopes(),
	}
}

// ProtectedResourceMetadata is RFC 9728 metadata for the sole OAuth resource.
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

func NewProtectedResourceMetadata(issuer string) ProtectedResourceMetadata {
	issuer = CanonicalIssuer(issuer)
	return ProtectedResourceMetadata{
		Resource:               ResourceURL(issuer),
		AuthorizationServers:   []string{issuer},
		ScopesSupported:        SupportedScopes(),
		BearerMethodsSupported: []string{"header"},
	}
}
