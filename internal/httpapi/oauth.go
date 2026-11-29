package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/AIShie-Education/AIShie-Core/internal/apperr"
	"github.com/AIShie-Education/AIShie-Core/internal/auth"
	"github.com/AIShie-Education/AIShie-Core/internal/canon"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
	"github.com/AIShie-Education/AIShie-Core/internal/domain"
	"github.com/AIShie-Education/AIShie-Core/internal/oauth"
)

const maxOAuthTokenBody = 16 << 10

// oauthIssuer is the canonical public Core origin. Production always uses
// PUBLIC_URL; deriving only as a test/development fallback never trusts
// X-Forwarded-Host or other client-supplied forwarding headers.
func (s *server) oauthIssuer(r *http.Request) string {
	if s.PublicURL != "" {
		return oauth.CanonicalIssuer(s.PublicURL)
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (s *server) oauthAuthorizationServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, oauth.NewAuthorizationServerMetadata(s.oauthIssuer(r)))
}

func (s *server) oauthProtectedResource(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, oauth.NewProtectedResourceMetadata(s.oauthIssuer(r)))
}

// oauthAuthorizeEntry handles direct hits to /oauth/authorize when Core serves
// standalone without a reverse proxy sitting in front of the SPA. In production,
// Caddy routes /oauth/authorize directly to the web front end.
func (s *server) oauthAuthorizeEntry(w http.ResponseWriter, r *http.Request) {
	if len(s.TrustedOrigins) == 0 {
		s.writeError(w, r, apperr.Missing("no front-end origin is configured for browser authorization"))
		return
	}
	u, err := url.Parse(strings.TrimRight(s.TrustedOrigins[0], "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		s.writeError(w, r, apperr.Missing("no front-end origin is configured for browser authorization"))
		return
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/oauth/authorize"
	src := r.URL.Query()
	fwd := url.Values{}
	for _, key := range []string{
		"response_type", "client_id", "redirect_uri",
		"code_challenge", "code_challenge_method", "scope", "state", "resource",
	} {
		if v := src.Get(key); v != "" {
			fwd.Set(key, v)
		}
	}
	u.RawQuery = fwd.Encode()
	w.Header().Set("Location", u.String())
	w.WriteHeader(http.StatusFound)
}

// oauthError is an OAuth endpoint error, never an apperr carrying
// database, provider or credential details.
func oauthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

func oauthInvalidClient(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="mcp-client"`)
	oauthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
}

func (s *server) parseClientCredentials(r *http.Request, form url.Values) (string, string, error) {
	clientIDText, secret := form.Get("client_id"), form.Get("client_secret")
	if id, pass, ok := r.BasicAuth(); ok {
		// HTTP Basic is preferred. Conflicting body credentials are ambiguous
		// and refused rather than silently choosing one.
		if (clientIDText != "" && clientIDText != id) || (secret != "" && secret != pass) {
			return "", "", errors.New("basic and form client credentials disagree")
		}
		clientIDText, secret = id, pass
	}
	return clientIDText, secret, nil
}

func (s *server) allowOAuthRate(w http.ResponseWriter, r *http.Request, keys []string, msg string) bool {
	for _, key := range keys {
		if ok, wait := s.OAuthTokenLimit.Allow(key); !ok {
			secs := max(1, int(math.Ceil(wait.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			oauthError(w, http.StatusTooManyRequests, "invalid_request", msg)
			return false
		}
	}
	return true
}

func (s *server) oauthToken(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the body must be application/x-www-form-urlencoded")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxOAuthTokenBody))
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the token request body could not be read")
		return
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the token request form is malformed")
		return
	}
	for _, field := range []string{
		"grant_type", "resource", "scope", "client_id", "client_secret",
		"code", "redirect_uri", "code_verifier", "refresh_token",
	} {
		if len(form[field]) > 1 {
			oauthError(w, http.StatusBadRequest, "invalid_request", field+" is given more than once")
			return
		}
	}

	grantType := form.Get("grant_type")
	switch grantType {
	case oauth.GrantClientCredentials, oauth.GrantAuthorizationCode, oauth.GrantRefreshToken:
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type",
			"only authorization_code, refresh_token, and client_credentials are supported")
		return
	}

	clientIDText, secret, credErr := s.parseClientCredentials(r, form)
	if credErr != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", credErr.Error())
		return
	}
	if clientIDText == "" {
		oauthInvalidClient(w)
		return
	}
	clientID, parseErr := uuid.Parse(clientIDText)
	if parseErr != nil {
		oauthInvalidClient(w)
		return
	}

	// Bound guessing both per client and per source address, using the same
	// proxy-aware address rule as sign-in. A refusal records no secret detail.
	keys := []string{"oauth-client:" + clientIDText}
	if addr, known := s.clientAddr(r); known {
		keys = append(keys, "oauth-address:"+addr)
	}
	if !s.allowOAuthRate(w, r, keys, "too many token requests") {
		return
	}

	issuer := s.oauthIssuer(r)
	canonicalResource := oauth.ResourceURL(issuer)

	switch grantType {
	case oauth.GrantClientCredentials:
		if secret == "" {
			oauthInvalidClient(w)
			return
		}
		issued, err := s.OAuth.IssueToken(r.Context(), clientID, secret, oauth.ParseScope(form.Get("scope")),
			form.Get("resource"), canonicalResource)
		s.writeOAuthTokenOutcome(w, issued.Value, "", issued.Scopes, err)

	case oauth.GrantAuthorizationCode:
		code := form.Get("code")
		redirectURI := form.Get("redirect_uri")
		verifier := form.Get("code_verifier")
		if code == "" || redirectURI == "" || verifier == "" {
			oauthError(w, http.StatusBadRequest, "invalid_request",
				"authorization_code requires code, redirect_uri, and code_verifier")
			return
		}
		issued, err := s.OAuth.ExchangeAuthorizationCode(r.Context(), oauth.CodeExchangeInput{
			ClientID: clientID, Secret: secret, Code: code, RedirectURI: redirectURI,
			CodeVerifier: verifier, Resource: form.Get("resource"),
		}, canonicalResource)
		s.writeOAuthTokenOutcome(w, issued.AccessToken, issued.RefreshToken, issued.Scopes, err)

	case oauth.GrantRefreshToken:
		rt := form.Get("refresh_token")
		if rt == "" {
			oauthError(w, http.StatusBadRequest, "invalid_request", "refresh_token requires refresh_token")
			return
		}
		issued, err := s.OAuth.RefreshAccessToken(r.Context(), oauth.RefreshInput{
			ClientID: clientID, Secret: secret, RefreshToken: rt,
			Requested: oauth.ParseScope(form.Get("scope")), Resource: form.Get("resource"),
		}, canonicalResource)
		s.writeOAuthTokenOutcome(w, issued.AccessToken, issued.RefreshToken, issued.Scopes, err)
	}
}

func (s *server) writeOAuthTokenOutcome(w http.ResponseWriter, accessToken, refreshToken string, scopes []string, err error) {
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		resp := map[string]any{
			"access_token": accessToken,
			"token_type":   "Bearer",
			"expires_in":   int(oauth.AccessTokenTTL.Seconds()),
			"scope":        oauth.ScopeString(scopes),
		}
		if refreshToken != "" {
			resp["refresh_token"] = refreshToken
		}
		writeJSON(w, http.StatusOK, resp)
	case errors.Is(err, oauth.ErrInvalidClient):
		oauthInvalidClient(w)
	case errors.Is(err, oauth.ErrUnauthorizedClient):
		oauthError(w, http.StatusBadRequest, "unauthorized_client", "this client is not permitted for that grant")
	case errors.Is(err, oauth.ErrInvalidScope):
		oauthError(w, http.StatusBadRequest, "invalid_scope", "requested scope is not allowed for this client")
	case errors.Is(err, oauth.ErrInvalidGrant):
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the authorization grant, verifier, redirect URI, or resource is not valid")
	default:
		s.Log.Error("OAuth token issue failed", "err", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "the token could not be issued")
	}
}

type registerClientIn struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

// oauthRegister implements RFC 7591 Dynamic Client Registration for public or
// confidential interactive OAuth 2.1 clients. Registered clients start unbound and
// must go through signed-in user consent on /oauth/authorize.
func (s *server) oauthRegister(w http.ResponseWriter, r *http.Request) {
	var keys []string
	if addr, known := s.clientAddr(r); known {
		keys = append(keys, "oauth-register:"+addr)
	}
	if !s.allowOAuthRate(w, r, keys, "too many client registrations") {
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "Content-Type must be application/json")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxOAuthTokenBody))
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "the registration body could not be read")
		return
	}
	var in registerClientIn
	if err := json.Unmarshal(body, &in); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "the registration body is malformed JSON")
		return
	}
	reg, err := s.OAuth.RegisterDynamicClient(r.Context(), oauth.RegisterInput{
		ClientName:              in.ClientName,
		RedirectURIs:            in.RedirectURIs,
		GrantTypes:              in.GrantTypes,
		ResponseTypes:           in.ResponseTypes,
		TokenEndpointAuthMethod: in.TokenEndpointAuthMethod,
		Scope:                   in.Scope,
	})
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		out := map[string]any{
			"client_id":                  reg.ClientID.String(),
			"client_id_issued_at":        reg.IssuedAt.Unix(),
			"client_name":                reg.ClientName,
			"redirect_uris":              reg.RedirectURIs,
			"grant_types":                reg.GrantTypes,
			"response_types":             reg.ResponseTypes,
			"token_endpoint_auth_method": reg.TokenEndpointAuthMethod,
			"scope":                      oauth.ScopeString(reg.Scopes),
		}
		if reg.ClientSecret != "" {
			out["client_secret"] = reg.ClientSecret
			out["client_secret_expires_at"] = 0
		}
		writeJSON(w, http.StatusCreated, out)
	case errors.Is(err, oauth.ErrInvalidRedirectURI):
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri",
			"redirect_uris must contain 1 to 10 HTTPS or loopback HTTP callback URLs without fragments")
	case errors.Is(err, oauth.ErrInvalidScope):
		oauthError(w, http.StatusBadRequest, "invalid_scope", "scope must be a non-empty subset of mcp.read and mcp.write")
	case errors.Is(err, oauth.ErrInvalidClientMetadata):
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid client registration metadata")
	default:
		s.Log.Error("OAuth client registration failed", "err", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "the client could not be registered")
	}
}

// oauthRevoke implements RFC 7009 token revocation for access or refresh tokens.
func (s *server) oauthRevoke(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the body must be application/x-www-form-urlencoded")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxOAuthTokenBody))
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the revocation body could not be read")
		return
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the revocation form is malformed")
		return
	}
	for _, field := range []string{"token", "token_type_hint", "client_id", "client_secret"} {
		if len(form[field]) > 1 {
			oauthError(w, http.StatusBadRequest, "invalid_request", field+" is given more than once")
			return
		}
	}
	token := form.Get("token")
	if token == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	clientIDText, secret, credErr := s.parseClientCredentials(r, form)
	if credErr != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", credErr.Error())
		return
	}
	if clientIDText == "" {
		oauthInvalidClient(w)
		return
	}
	clientID, parseErr := uuid.Parse(clientIDText)
	if parseErr != nil {
		oauthInvalidClient(w)
		return
	}
	keys := []string{"oauth-client:" + clientIDText}
	if addr, known := s.clientAddr(r); known {
		keys = append(keys, "oauth-address:"+addr)
	}
	if !s.allowOAuthRate(w, r, keys, "too many revocation requests") {
		return
	}
	err = s.OAuth.RevokeToken(r.Context(), clientID, secret, token)
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{})
	case errors.Is(err, oauth.ErrInvalidClient):
		oauthInvalidClient(w)
	default:
		s.Log.Error("OAuth token revocation failed", "err", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "the token could not be revoked")
	}
}

func (s *server) authorizeCaller(r *http.Request) (uuid.UUID, bool, error) {
	p := r.Context().Value(callerKey{}).(auth.Principal)
	if p.Kind != auth.KindSession {
		return uuid.Nil, false, apperr.Forbid("OAuth authorization requires a signed-in browser session")
	}
	a, err := dbq.New(s.Pool).GetActor(r.Context(), p.ActorID)
	if err != nil {
		return uuid.Nil, false, err
	}
	if a.Kind != "human" || a.Status != domain.ActorActive {
		return uuid.Nil, false, apperr.Forbid("only an active person may authorize an MCP client")
	}
	isAdmin := a.PlatformRole != nil && (*a.PlatformRole == domain.PlatformRoot || *a.PlatformRole == domain.PlatformAdmin)
	return p.ActorID, isAdmin, nil
}

func (s *server) oauthAuthorizePreview(w http.ResponseWriter, r *http.Request) {
	callerID, isAdmin, err := s.authorizeCaller(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	clientID, err := uuid.Parse(strings.TrimSpace(q.Get("client_id")))
	if err != nil {
		s.writeError(w, r, apperr.Invalid("client_id must be a valid UUID"))
		return
	}
	preview, err := s.OAuth.InspectAuthorization(r.Context(), callerID, isAdmin, oauth.AuthorizeQuery{
		ResponseType:        q.Get("response_type"),
		ClientID:            clientID,
		RedirectURI:         q.Get("redirect_uri"),
		CodeChallenge:       q.Get("code_challenge"),
		CodeChallengeMethod: q.Get("code_challenge_method"),
		Scope:               q.Get("scope"),
		State:               q.Get("state"),
		Resource:            q.Get("resource"),
	}, oauth.ResourceURL(s.oauthIssuer(r)))
	if err != nil {
		s.writeAuthorizeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, preview)
}

type authorizeDecisionIn struct {
	Approve             bool       `json:"approve"`
	ResponseType        string     `json:"response_type"`
	ClientID            uuid.UUID  `json:"client_id"`
	RedirectURI         string     `json:"redirect_uri"`
	CodeChallenge       string     `json:"code_challenge"`
	CodeChallengeMethod string     `json:"code_challenge_method"`
	Scope               string     `json:"scope"`
	State               string     `json:"state"`
	Resource            string     `json:"resource"`
	AgentID             *uuid.UUID `json:"agent_id"`
	Scopes              []string   `json:"scopes"`
}

func (s *server) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	callerID, isAdmin, err := s.authorizeCaller(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := canon.Check(body); err != nil {
		s.writeError(w, r, apperr.Invalid("the body: %v", err))
		return
	}
	var in authorizeDecisionIn
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		s.writeError(w, r, apperr.Invalid("the body must be JSON: %v", err))
		return
	}
	redirectTo, err := s.OAuth.CreateAuthorizationCode(r.Context(), callerID, isAdmin, oauth.AuthorizeDecision{
		Query: oauth.AuthorizeQuery{
			ResponseType:        in.ResponseType,
			ClientID:            in.ClientID,
			RedirectURI:         in.RedirectURI,
			CodeChallenge:       in.CodeChallenge,
			CodeChallengeMethod: in.CodeChallengeMethod,
			Scope:               in.Scope,
			State:               in.State,
			Resource:            in.Resource,
		},
		Approve: in.Approve,
		AgentID: in.AgentID,
		Scopes:  in.Scopes,
	}, oauth.ResourceURL(s.oauthIssuer(r)))
	if err != nil {
		s.writeAuthorizeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"redirect_to": redirectTo})
}

func (s *server) writeAuthorizeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, oauth.ErrInvalidClient):
		s.writeError(w, r, apperr.Missing("this OAuth client was not found or has been revoked"))
	case errors.Is(err, oauth.ErrInvalidRedirectURI):
		s.writeError(w, r, apperr.Invalid("redirect_uri does not match this client's registered callbacks"))
	case errors.Is(err, oauth.ErrUnauthorizedClient):
		s.writeError(w, r, apperr.Invalid("this OAuth client does not support browser authorization_code"))
	case errors.Is(err, oauth.ErrUnsupportedResponseType):
		s.writeError(w, r, apperr.Invalid("response_type must be code"))
	case errors.Is(err, oauth.ErrInvalidScope):
		s.writeError(w, r, apperr.Invalid("requested scope is not allowed for this client"))
	case errors.Is(err, oauth.ErrInvalidGrant):
		s.writeError(w, r, apperr.Invalid("resource must be the canonical public /mcp URL"))
	case errors.Is(err, oauth.ErrInvalidRequest):
		s.writeError(w, r, apperr.Invalid("an OAuth 2.1 authorization request requires S256 PKCE and an active MCP agent"))
	case errors.Is(err, oauth.ErrAccessDenied):
		s.writeError(w, r, apperr.Forbid("you cannot authorize this client for that agent"))
	default:
		s.writeError(w, r, err)
	}
}
