// Package oauth implements Core's OAuth 2.1 and Client Credentials authorization
// for /mcp: Authorization Code + PKCE S256, rotating Refresh Tokens, RFC 7591
// Dynamic Client Registration, RFC 7009 Token Revocation, and M2M Client Credentials.
package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AIShie-Education/AIShie-Core/internal/db"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
	"github.com/AIShie-Education/AIShie-Core/internal/domain"
	"github.com/AIShie-Education/AIShie-Core/internal/ids"
)

const (
	// AccessTokenTTL is the lifetime of opaque OAuth access tokens.
	AccessTokenTTL = 10 * time.Minute
	// AuthCodeTTL is the lifetime of single-use authorization codes.
	AuthCodeTTL = 5 * time.Minute
	// RefreshTokenTTL is the lifetime of each rotating refresh token.
	RefreshTokenTTL = 30 * 24 * time.Hour

	defaultDynamicClientName = "MCP Client"
	maxClientNameRunes       = 200
)

var errReplayDetected = errors.New("oauth replay detected")

// Service issues and verifies OAuth 2.1 grants and tokens. Its only persistent state
// is in PostgreSQL, so every Core instance applies the same rotation and revocation.
type Service struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool, now: time.Now}
}

// SetClock replaces the clock, for tests of expiry.
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// IssuedToken is a client_credentials access token response payload.
type IssuedToken struct {
	Value     string
	Scopes    []string
	ExpiresAt time.Time
}

// IssuedGrant is an OAuth 2.1 access + rotating refresh token pair.
type IssuedGrant struct {
	AccessToken  string
	RefreshToken string
	Scopes       []string
	ExpiresAt    time.Time
}

// IssueToken verifies a client secret and issues an opaque token via client_credentials
// for the canonical public /mcp resource.
func (s *Service) IssueToken(ctx context.Context, clientID uuid.UUID, secret string, requested []string,
	resource, canonicalResource string) (IssuedToken, error) {
	if resource != "" && resource != canonicalResource {
		return IssuedToken{}, ErrInvalidGrant
	}
	var out IssuedToken
	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		client, err := q.LockOAuthClientForToken(ctx, clientID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidClient
		}
		if err != nil {
			return err
		}
		if client.RevokedAt != nil || client.SecretHash == nil ||
			!MatchesClientSecret(secret, *client.SecretHash) {
			return ErrInvalidClient
		}
		if !slices.Contains(client.GrantTypes, GrantClientCredentials) || client.AgentActorID == nil {
			return ErrUnauthorizedClient
		}
		if !agentUsable(client.AgentKind, client.AgentStatus, client.AgentOwnerActorID, client.AgentOwnerStatus) {
			return ErrInvalidClient
		}
		scopes, err := RequestedScopes(requested, client.Scopes)
		if err != nil {
			return err
		}
		token, err := NewAccessToken()
		if err != nil {
			return err
		}
		now := s.now()
		out = IssuedToken{Value: token.Value, Scopes: scopes, ExpiresAt: now.Add(AccessTokenTTL)}
		return q.InsertOAuthAccessToken(ctx, dbq.InsertOAuthAccessTokenParams{
			ID: ids.New(), ClientID: client.ID, AgentActorID: *client.AgentActorID, TokenHash: token.Hash,
			Scopes: scopes, Resource: Resource, CreatedAt: now, ExpiresAt: out.ExpiresAt,
		})
	})
	if err != nil {
		return IssuedToken{}, err
	}
	return out, nil
}

// RegisterInput is the validated subset of RFC 7591 client registration metadata.
type RegisterInput struct {
	ClientName              string
	RedirectURIs            []string
	GrantTypes              []string
	ResponseTypes           []string
	TokenEndpointAuthMethod string
	Scope                   string
}

// RegisteredClient is the RFC 7591 registration response payload.
type RegisteredClient struct {
	ClientID                uuid.UUID
	ClientSecret            string
	ClientName              string
	RedirectURIs            []string
	GrantTypes              []string
	ResponseTypes           []string
	TokenEndpointAuthMethod string
	Scopes                  []string
	IssuedAt                time.Time
}

// RegisterDynamicClient implements RFC 7591 dynamic client registration for
// interactive OAuth 2.1 clients (authorization_code + refresh_token, never client_credentials).
func (s *Service) RegisterDynamicClient(ctx context.Context, in RegisterInput) (RegisteredClient, error) {
	if len(in.RedirectURIs) == 0 {
		return RegisteredClient{}, ErrInvalidRedirectURI
	}
	redirects, err := ValidateRedirectURIs(in.RedirectURIs)
	if err != nil {
		return RegisteredClient{}, err
	}
	name := strings.TrimSpace(in.ClientName)
	if name == "" {
		name = defaultDynamicClientName
	} else if utf8.RuneCountInString(name) > maxClientNameRunes {
		return RegisteredClient{}, ErrInvalidClientMetadata
	}

	grants := in.GrantTypes
	if len(grants) == 0 {
		grants = []string{GrantAuthorizationCode, GrantRefreshToken}
	} else {
		cleanedGrants := make([]string, 0, len(grants))
		for _, g := range grants {
			if g == GrantClientCredentials || (g != GrantAuthorizationCode && g != GrantRefreshToken) {
				return RegisteredClient{}, ErrInvalidClientMetadata
			}
			if !slices.Contains(cleanedGrants, g) {
				cleanedGrants = append(cleanedGrants, g)
			}
		}
		if !slices.Contains(cleanedGrants, GrantAuthorizationCode) {
			return RegisteredClient{}, ErrInvalidClientMetadata
		}
		grants = cleanedGrants
	}

	if len(in.ResponseTypes) > 0 {
		for _, rt := range in.ResponseTypes {
			if rt != "code" {
				return RegisteredClient{}, ErrInvalidClientMetadata
			}
		}
	}

	authMethod := strings.TrimSpace(in.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = AuthMethodClientSecretBasic
	} else if !slices.Contains(supportedAuthMethods, authMethod) {
		return RegisteredClient{}, ErrInvalidClientMetadata
	}

	var scopes []string
	if strings.TrimSpace(in.Scope) == "" {
		scopes = SupportedScopes()
	} else {
		scopes, err = ClientScopes(ParseScope(in.Scope))
		if err != nil {
			return RegisteredClient{}, ErrInvalidScope
		}
	}

	var secretHash *string
	var secretPlain string
	if authMethod != AuthMethodNone {
		sec, err := NewClientSecret()
		if err != nil {
			return RegisteredClient{}, err
		}
		secretHash = &sec.Hash
		secretPlain = sec.Value
	}

	id := ids.New()
	now := s.now()
	if err := dbq.New(s.pool).InsertOAuthClient(ctx, dbq.InsertOAuthClientParams{
		ID: id, AgentActorID: nil, Label: name, SecretHash: secretHash, Scopes: scopes,
		RedirectUris: redirects, GrantTypes: grants, TokenEndpointAuthMethod: authMethod,
		Dynamic: true, CreatedByActorID: nil, CreatedAt: now,
	}); err != nil {
		return RegisteredClient{}, err
	}
	return RegisteredClient{
		ClientID: id, ClientSecret: secretPlain, ClientName: name, RedirectURIs: redirects,
		GrantTypes: grants, ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: authMethod,
		Scopes: scopes, IssuedAt: now,
	}, nil
}

// AuthorizeQuery captures incoming OAuth 2.1 authorization request parameters.
type AuthorizeQuery struct {
	ResponseType        string
	ClientID            uuid.UUID
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	Scope               string
	State               string
	Resource            string
}

// AuthorizeClientInfo describes the OAuth client for consent UI rendering.
type AuthorizeClientInfo struct {
	ClientID     uuid.UUID `json:"client_id"`
	Label        string    `json:"label"`
	Dynamic      bool      `json:"dynamic"`
	RedirectHost string    `json:"redirect_host"`
}

// AuthorizeAgentInfo describes an eligible or pre-bound MCP agent for consent UI rendering.
type AuthorizeAgentInfo struct {
	ActorID     uuid.UUID `json:"actor_id"`
	DisplayName string    `json:"display_name"`
	Seats       int64     `json:"seats"`
}

// AuthorizePreview describes a validated authorization request shown to a signed-in user.
type AuthorizePreview struct {
	Client          AuthorizeClientInfo  `json:"client"`
	BoundAgent      *AuthorizeAgentInfo  `json:"bound_agent,omitempty"`
	EligibleAgents  []AuthorizeAgentInfo `json:"eligible_agents"`
	AllowedScopes   []string             `json:"allowed_scopes"`
	RequestedScopes []string             `json:"requested_scopes"`
}

// AuthorizeDecision represents the signed-in user's approve or deny decision.
type AuthorizeDecision struct {
	Query   AuthorizeQuery
	Approve bool
	AgentID *uuid.UUID
	Scopes  []string
}

func validateAuthorizeClientAndParams(q *dbq.Queries, ctx context.Context, callerID uuid.UUID, isAdmin bool,
	req AuthorizeQuery, canonicalResource string, now time.Time) (dbq.GetOAuthClientByIDRow, []string, error) {
	client, err := q.GetOAuthClientByID(ctx, req.ClientID)
	if errors.Is(err, pgx.ErrNoRows) {
		return dbq.GetOAuthClientByIDRow{}, nil, ErrInvalidClient
	}
	if err != nil {
		return dbq.GetOAuthClientByIDRow{}, nil, err
	}
	if client.RevokedAt != nil {
		return dbq.GetOAuthClientByIDRow{}, nil, ErrInvalidClient
	}
	if !slices.Contains(client.GrantTypes, GrantAuthorizationCode) {
		return dbq.GetOAuthClientByIDRow{}, nil, ErrUnauthorizedClient
	}
	if !MatchRedirectURI(req.RedirectURI, client.RedirectUris) {
		return dbq.GetOAuthClientByIDRow{}, nil, ErrInvalidRedirectURI
	}
	if req.ResponseType != "code" {
		return dbq.GetOAuthClientByIDRow{}, nil, ErrUnsupportedResponseType
	}
	if req.CodeChallengeMethod != "S256" || !ValidCodeChallenge(req.CodeChallenge) {
		return dbq.GetOAuthClientByIDRow{}, nil, ErrInvalidRequest
	}
	if req.Resource != "" && req.Resource != canonicalResource {
		return dbq.GetOAuthClientByIDRow{}, nil, ErrInvalidGrant
	}
	if client.AgentActorID != nil {
		if client.AgentKind == nil || client.AgentStatus == nil ||
			!agentUsable(*client.AgentKind, *client.AgentStatus, client.AgentOwnerActorID, client.AgentOwnerStatus) {
			return dbq.GetOAuthClientByIDRow{}, nil, ErrInvalidClient
		}
		if client.AgentHosting != "" && client.AgentHosting != string(domain.HostingMCP) {
			return dbq.GetOAuthClientByIDRow{}, nil, ErrAccessDenied
		}
		if !isAdmin && (client.AgentOwnerActorID == nil || *client.AgentOwnerActorID != callerID) {
			return dbq.GetOAuthClientByIDRow{}, nil, ErrAccessDenied
		}
	}
	reqScopes, err := RequestedScopes(ParseScope(req.Scope), client.Scopes)
	if err != nil {
		return dbq.GetOAuthClientByIDRow{}, nil, err
	}
	_ = now
	return client, reqScopes, nil
}

// InspectAuthorization validates an incoming OAuth 2.1 authorization request
// and returns the client metadata, bound/eligible agents, and scopes for consent UI.
func (s *Service) InspectAuthorization(ctx context.Context, callerID uuid.UUID, isAdmin bool,
	req AuthorizeQuery, canonicalResource string) (AuthorizePreview, error) {
	q := dbq.New(s.pool)
	now := s.now()
	client, reqScopes, err := validateAuthorizeClientAndParams(q, ctx, callerID, isAdmin, req, canonicalResource, now)
	if err != nil {
		return AuthorizePreview{}, err
	}
	out := AuthorizePreview{
		Client: AuthorizeClientInfo{
			ClientID:     client.ID,
			Label:        client.Label,
			Dynamic:      client.Dynamic,
			RedirectHost: RedirectHost(req.RedirectURI),
		},
		EligibleAgents:  []AuthorizeAgentInfo{},
		AllowedScopes:   slices.Clone(client.Scopes),
		RequestedScopes: reqScopes,
	}
	if client.AgentActorID != nil {
		ag, err := q.GetMCPAgentForAuthorize(ctx, dbq.GetMCPAgentForAuthorizeParams{ID: *client.AgentActorID, Now: &now})
		if err != nil {
			return AuthorizePreview{}, err
		}
		info := AuthorizeAgentInfo{ActorID: ag.ID, DisplayName: ag.DisplayName, Seats: ag.Seats}
		out.BoundAgent = &info
		return out, nil
	}
	rows, err := q.ListActiveMCPAgentsForOwner(ctx, dbq.ListActiveMCPAgentsForOwnerParams{OwnerActorID: &callerID, Now: &now})
	if err != nil {
		return AuthorizePreview{}, err
	}
	for _, r := range rows {
		out.EligibleAgents = append(out.EligibleAgents, AuthorizeAgentInfo{ActorID: r.ID, DisplayName: r.DisplayName, Seats: r.Seats})
	}
	return out, nil
}

// CreateAuthorizationCode completes the human consent step (approve or deny) and
// returns the exact redirect URL carrying either code+state or error=access_denied+state.
func (s *Service) CreateAuthorizationCode(ctx context.Context, callerID uuid.UUID, isAdmin bool,
	decision AuthorizeDecision, canonicalResource string) (string, error) {
	q := dbq.New(s.pool)
	now := s.now()
	req := decision.Query

	if !decision.Approve {
		client, err := q.GetOAuthClientByID(ctx, req.ClientID)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrInvalidClient
		}
		if err != nil {
			return "", err
		}
		if client.RevokedAt != nil {
			return "", ErrInvalidClient
		}
		if !slices.Contains(client.GrantTypes, GrantAuthorizationCode) {
			return "", ErrUnauthorizedClient
		}
		if !MatchRedirectURI(req.RedirectURI, client.RedirectUris) {
			return "", ErrInvalidRedirectURI
		}
		return buildRedirectURL(req.RedirectURI, map[string]string{
			"error":             "access_denied",
			"error_description": "the resource owner denied access",
			"state":             req.State,
		}), nil
	}

	client, reqScopes, err := validateAuthorizeClientAndParams(q, ctx, callerID, isAdmin, req, canonicalResource, now)
	if err != nil {
		return "", err
	}

	var agentID uuid.UUID
	if client.AgentActorID != nil {
		if decision.AgentID != nil && *decision.AgentID != uuid.Nil && *decision.AgentID != *client.AgentActorID {
			return "", ErrInvalidRequest
		}
		agentID = *client.AgentActorID
	} else {
		if decision.AgentID == nil || *decision.AgentID == uuid.Nil {
			return "", ErrInvalidRequest
		}
		ag, err := q.GetMCPAgentForAuthorize(ctx, dbq.GetMCPAgentForAuthorizeParams{ID: *decision.AgentID, Now: &now})
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrAccessDenied
		}
		if err != nil {
			return "", err
		}
		if !agentUsable("agent", ag.Status, ag.OwnerActorID, ag.OwnerStatus) ||
			(ag.Hosting != "" && ag.Hosting != string(domain.HostingMCP)) {
			return "", ErrAccessDenied
		}
		if !isAdmin && (ag.OwnerActorID == nil || *ag.OwnerActorID != callerID) {
			return "", ErrAccessDenied
		}
		agentID = ag.ID
	}

	grantedScopes := reqScopes
	if len(decision.Scopes) > 0 {
		grantedScopes, err = RequestedScopes(decision.Scopes, client.Scopes)
		if err != nil {
			return "", err
		}
	}

	code, err := NewAuthCode()
	if err != nil {
		return "", err
	}
	if err := q.InsertOAuthAuthorizationCode(ctx, dbq.InsertOAuthAuthorizationCodeParams{
		ID: ids.New(), ClientID: client.ID, AgentActorID: agentID, AuthorizedByActorID: callerID,
		CodeHash: code.Hash, RedirectUri: req.RedirectURI, Scopes: grantedScopes, Resource: Resource,
		CodeChallenge: req.CodeChallenge, CodeChallengeMethod: req.CodeChallengeMethod,
		CreatedAt: now, ExpiresAt: now.Add(AuthCodeTTL),
	}); err != nil {
		return "", err
	}
	return buildRedirectURL(req.RedirectURI, map[string]string{
		"code":  code.Value,
		"state": req.State,
	}), nil
}

// CodeExchangeInput captures authorization_code grant token exchange parameters.
type CodeExchangeInput struct {
	ClientID     uuid.UUID
	Secret       string
	Code         string
	RedirectURI  string
	CodeVerifier string
	Resource     string
}

// ExchangeAuthorizationCode validates PKCE S256, client authentication, redirect_uri,
// resource indicator, and code single-use; replaying an already-used code revokes
// its grant family (access + refresh tokens) in a committed transaction.
func (s *Service) ExchangeAuthorizationCode(ctx context.Context, in CodeExchangeInput,
	canonicalResource string) (IssuedGrant, error) {
	if !ShapedAuthCode(in.Code) || in.RedirectURI == "" || !ValidCodeVerifier(in.CodeVerifier) {
		return IssuedGrant{}, ErrInvalidGrant
	}
	if in.Resource != "" && in.Resource != canonicalResource {
		return IssuedGrant{}, ErrInvalidGrant
	}

	var out IssuedGrant
	var replayGrantID *uuid.UUID

	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		row, err := q.LockOAuthAuthorizationCodeByHash(ctx, hashSecret(in.Code))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidGrant
		}
		if err != nil {
			return err
		}
		if row.ClientID != in.ClientID || row.ClientRevokedAt != nil ||
			!authenticateClient(row.ClientAuthMethod, row.ClientSecretHash, in.Secret) {
			return ErrInvalidClient
		}
		if !slices.Contains(row.ClientGrantTypes, GrantAuthorizationCode) {
			return ErrUnauthorizedClient
		}
		if row.UsedAt != nil {
			id := row.ID
			replayGrantID = &id
			return errReplayDetected
		}
		now := s.now()
		if row.RevokedAt != nil || !row.ExpiresAt.After(now) ||
			row.RedirectUri != in.RedirectURI || row.Resource != Resource ||
			!VerifyPKCES256(in.CodeVerifier, row.CodeChallenge) {
			return ErrInvalidGrant
		}
		if !agentUsable(row.AgentKind, row.AgentStatus, row.AgentOwnerActorID, row.AgentOwnerStatus) {
			return ErrInvalidClient
		}
		if err := q.MarkOAuthAuthorizationCodeUsed(ctx, dbq.MarkOAuthAuthorizationCodeUsedParams{
			ID: row.ID, UsedAt: &now,
		}); err != nil {
			return err
		}
		grantID := row.ID
		out, err = issueGrantTokens(ctx, q, row.ClientID, row.AgentActorID, grantID, &row.AuthorizedByActorID,
			row.ClientGrantTypes, row.Scopes, now)
		return err
	})
	if errors.Is(err, errReplayDetected) && replayGrantID != nil {
		_ = revokeGrant(ctx, s.pool, *replayGrantID, s.now())
		return IssuedGrant{}, ErrInvalidGrant
	}
	if err != nil {
		return IssuedGrant{}, err
	}
	return out, nil
}

// RefreshInput captures refresh_token grant parameters.
type RefreshInput struct {
	ClientID     uuid.UUID
	Secret       string
	RefreshToken string
	Requested    []string
	Resource     string
}

// RefreshAccessToken exchanges a refresh token for a fresh access token.
// Per OAuth 2.1 §4.3.1, public clients (auth method "none") enforce strict single-use
// rotation where replaying a rotated refresh token revokes the entire grant family;
// confidential clients keep their sender-constrained refresh token reusable across
// concurrent requests until revoked or expired.
func (s *Service) RefreshAccessToken(ctx context.Context, in RefreshInput, canonicalResource string) (IssuedGrant, error) {
	if !ShapedRefreshToken(in.RefreshToken) {
		return IssuedGrant{}, ErrInvalidGrant
	}
	if in.Resource != "" && in.Resource != canonicalResource {
		return IssuedGrant{}, ErrInvalidGrant
	}

	var out IssuedGrant
	var replayGrantID *uuid.UUID

	err := db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		row, err := q.LockOAuthRefreshTokenByHash(ctx, hashSecret(in.RefreshToken))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidGrant
		}
		if err != nil {
			return err
		}
		if row.ClientID != in.ClientID || row.ClientRevokedAt != nil ||
			!authenticateClient(row.ClientAuthMethod, row.ClientSecretHash, in.Secret) {
			return ErrInvalidClient
		}
		if !slices.Contains(row.ClientGrantTypes, GrantRefreshToken) {
			return ErrUnauthorizedClient
		}
		publicClient := row.ClientAuthMethod == AuthMethodNone
		if publicClient && row.RotatedAt != nil {
			id := row.GrantID
			replayGrantID = &id
			return errReplayDetected
		}
		now := s.now()
		if row.RevokedAt != nil || !row.ExpiresAt.After(now) || row.Resource != Resource {
			return ErrInvalidGrant
		}
		if !agentUsable(row.AgentKind, row.AgentStatus, row.AgentOwnerActorID, row.AgentOwnerStatus) {
			return ErrInvalidClient
		}
		scopes, err := RequestedScopes(in.Requested, row.Scopes)
		if err != nil {
			return err
		}
		if !publicClient {
			accessVal, expiresAt, err := issueGrantAccessToken(ctx, q, row.ClientID, row.AgentActorID, row.GrantID, scopes, now)
			if err != nil {
				return err
			}
			out = IssuedGrant{AccessToken: accessVal, RefreshToken: in.RefreshToken, Scopes: scopes, ExpiresAt: expiresAt}
			return nil
		}
		if err := q.MarkOAuthRefreshTokenRotated(ctx, dbq.MarkOAuthRefreshTokenRotatedParams{
			ID: row.ID, RotatedAt: &now,
		}); err != nil {
			return err
		}
		out, err = issueGrantTokens(ctx, q, row.ClientID, row.AgentActorID, row.GrantID, row.AuthorizedByActorID,
			row.ClientGrantTypes, scopes, now)
		return err
	})
	if errors.Is(err, errReplayDetected) && replayGrantID != nil {
		_ = revokeGrant(ctx, s.pool, *replayGrantID, s.now())
		return IssuedGrant{}, ErrInvalidGrant
	}
	if err != nil {
		return IssuedGrant{}, err
	}
	return out, nil
}

// RevokeToken implements RFC 7009 token revocation for an access token (aiso_) or
// refresh token (aisor_, revoking the entire grant family). Unknown tokens succeed per RFC 7009.
func (s *Service) RevokeToken(ctx context.Context, clientID uuid.UUID, secret, presented string) error {
	return db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		client, err := q.LockOAuthClientForToken(ctx, clientID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidClient
		}
		if err != nil {
			return err
		}
		if client.RevokedAt != nil || !authenticateClient(client.TokenEndpointAuthMethod, client.SecretHash, secret) {
			return ErrInvalidClient
		}
		now := s.now()
		switch {
		case ShapedAccessToken(presented):
			return q.RevokeOAuthAccessTokenByHash(ctx, dbq.RevokeOAuthAccessTokenByHashParams{
				TokenHash: hashSecret(presented), ClientID: client.ID, RevokedAt: &now,
			})
		case ShapedRefreshToken(presented):
			row, err := q.LockOAuthRefreshTokenByHash(ctx, hashSecret(presented))
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if row.ClientID != client.ID {
				return nil
			}
			if err := q.RevokeOAuthGrantRefreshTokens(ctx, dbq.RevokeOAuthGrantRefreshTokensParams{
				GrantID: row.GrantID, RevokedAt: &now,
			}); err != nil {
				return err
			}
			return q.RevokeOAuthGrantAccessTokens(ctx, dbq.RevokeOAuthGrantAccessTokensParams{
				GrantID: &row.GrantID, RevokedAt: &now,
			})
		default:
			return nil
		}
	})
}

func issueGrantAccessToken(ctx context.Context, q *dbq.Queries, clientID, agentActorID, grantID uuid.UUID,
	scopes []string, now time.Time) (string, time.Time, error) {
	access, err := NewAccessToken()
	if err != nil {
		return "", time.Time{}, err
	}
	expiresAt := now.Add(AccessTokenTTL)
	if err := q.InsertOAuthAccessToken(ctx, dbq.InsertOAuthAccessTokenParams{
		ID: ids.New(), ClientID: clientID, AgentActorID: agentActorID, GrantID: &grantID,
		TokenHash: access.Hash, Scopes: scopes, Resource: Resource, CreatedAt: now, ExpiresAt: expiresAt,
	}); err != nil {
		return "", time.Time{}, err
	}
	return access.Value, expiresAt, nil
}

func issueGrantTokens(ctx context.Context, q *dbq.Queries, clientID, agentActorID, grantID uuid.UUID,
	authorizedBy *uuid.UUID, clientGrantTypes, scopes []string, now time.Time) (IssuedGrant, error) {
	accessVal, expiresAt, err := issueGrantAccessToken(ctx, q, clientID, agentActorID, grantID, scopes, now)
	if err != nil {
		return IssuedGrant{}, err
	}
	out := IssuedGrant{AccessToken: accessVal, Scopes: scopes, ExpiresAt: expiresAt}
	if slices.Contains(clientGrantTypes, GrantRefreshToken) {
		refresh, err := NewRefreshToken()
		if err != nil {
			return IssuedGrant{}, err
		}
		if err := q.InsertOAuthRefreshToken(ctx, dbq.InsertOAuthRefreshTokenParams{
			ID: ids.New(), GrantID: grantID, ClientID: clientID, AgentActorID: agentActorID,
			AuthorizedByActorID: authorizedBy, TokenHash: refresh.Hash, Scopes: scopes,
			Resource: Resource, CreatedAt: now, ExpiresAt: now.Add(RefreshTokenTTL),
		}); err != nil {
			return IssuedGrant{}, err
		}
		out.RefreshToken = refresh.Value
	}
	return out, nil
}

func revokeGrant(ctx context.Context, pool *pgxpool.Pool, grantID uuid.UUID, now time.Time) error {
	return db.InTx(ctx, pool, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		if err := q.RevokeOAuthGrantRefreshTokens(ctx, dbq.RevokeOAuthGrantRefreshTokensParams{
			GrantID: grantID, RevokedAt: &now,
		}); err != nil {
			return err
		}
		return q.RevokeOAuthGrantAccessTokens(ctx, dbq.RevokeOAuthGrantAccessTokensParams{
			GrantID: &grantID, RevokedAt: &now,
		})
	})
}

func authenticateClient(authMethod string, secretHash *string, presentedSecret string) bool {
	if authMethod == AuthMethodNone {
		return presentedSecret == ""
	}
	return presentedSecret != "" && secretHash != nil && MatchesClientSecret(presentedSecret, *secretHash)
}

func buildRedirectURL(base string, params map[string]string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// agentUsable is agent_runtime.issue_token's standing rule: an agent and, when
// it has an owner, its owner must both be active. A missing owner row fails
// closed rather than leaving an owned agent running after owner deletion.
func agentUsable(kind, status string, ownerID *uuid.UUID, ownerStatus *string) bool {
	if kind != "agent" || status != domain.ActorActive {
		return false
	}
	return ownerID == nil || (ownerStatus != nil && *ownerStatus == domain.ActorActive)
}

// TokenInfo is what an OAuth bearer token authenticates on /mcp. TokenID is
// the access-token row id, not a legacy credential id.
type TokenInfo struct {
	AgentActorID uuid.UUID
	TokenID      uuid.UUID
	ClientID     uuid.UUID
	Scopes       []string
	ExpiresAt    time.Time
}

// Authenticate checks an opaque token, its client and its agent on every MCP
// request. Expiry, rotation, client revocation and agent suspension therefore
// take effect without waiting for a sweep.
func (s *Service) Authenticate(ctx context.Context, presented string) (TokenInfo, error) {
	if !ShapedAccessToken(presented) {
		return TokenInfo{}, ErrInvalidToken
	}
	q := dbq.New(s.pool)
	row, err := q.GetOAuthAccessTokenByHash(ctx, hashSecret(presented))
	if errors.Is(err, pgx.ErrNoRows) {
		return TokenInfo{}, ErrInvalidToken
	}
	if err != nil {
		return TokenInfo{}, fmt.Errorf("lookup oauth token: %w", err)
	}
	now := s.now()
	if row.Resource != Resource || row.RevokedAt != nil || row.ClientRevokedAt != nil ||
		!agentUsable(row.AgentKind, row.AgentStatus, row.AgentOwnerActorID, row.AgentOwnerStatus) || !row.ExpiresAt.After(now) {
		return TokenInfo{}, ErrInvalidToken
	}
	// Usage accounting is best effort, exactly as it is for legacy tokens.
	_ = q.TouchOAuthAccessToken(ctx, dbq.TouchOAuthAccessTokenParams{ID: row.ID, LastUsedAt: &now})
	return TokenInfo{AgentActorID: row.AgentActorID, TokenID: row.ID, ClientID: row.ClientID,
		Scopes: append([]string(nil), row.Scopes...), ExpiresAt: row.ExpiresAt}, nil
}
