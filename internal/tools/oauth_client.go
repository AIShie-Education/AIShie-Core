package tools

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AIShie-Education/AIShie-Core/internal/apperr"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
	"github.com/AIShie-Education/AIShie-Core/internal/domain"
	"github.com/AIShie-Education/AIShie-Core/internal/ids"
	"github.com/AIShie-Education/AIShie-Core/internal/oauth"
	"github.com/AIShie-Education/AIShie-Core/internal/tool"
)

// OAuth clients are machine or OAuth 2.1 credentials of Agent actors. Their owner
// or a platform administrator manages them here; interactive browser clients obtain
// user consent at /oauth/authorize and exchange codes with PKCE S256 at /v1/oauth/token.
func oauthClientTools() []tool.Tool {
	return []tool.Tool{oauthClientCreate(), oauthClientList(), oauthClientRotate(), oauthClientRevoke()}
}

const maxOAuthClientLabel = 200

// manageableOAuthAgent applies owner-or-platform-administrator authorization.
// It reads kind only to enforce that the client belongs to an Agent, never to
// infer a course permission or roster role.
func manageableOAuthAgent(ctx context.Context, q dbq.Querier, caller domain.Actor, agentID uuid.UUID) (dbq.Actor, error) {
	a, err := q.GetActor(ctx, agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, errNotYourAgent
	}
	if err != nil {
		return a, err
	}
	admin := caller.PlatformRole == domain.PlatformRoot || caller.PlatformRole == domain.PlatformAdmin
	if a.Kind != "agent" || (!admin && (a.OwnerActorID == nil || *a.OwnerActorID != caller.ID)) {
		return a, errNotYourAgent
	}
	return a, nil
}

func oauthClientTarget(agentID uuid.UUID) tool.Target {
	return tool.Target{Type: "actor", ID: &agentID}
}

type OAuthClientView struct {
	ClientID                uuid.UUID  `json:"client_id"`
	AgentActorID            uuid.UUID  `json:"agent_actor_id"`
	Label                   string     `json:"label"`
	Scopes                  []string   `json:"scopes"`
	RedirectURIs            []string   `json:"redirect_uris"`
	GrantTypes              []string   `json:"grant_types"`
	TokenEndpointAuthMethod string     `json:"token_endpoint_auth_method"`
	CreatedByActorID        *uuid.UUID `json:"created_by_actor_id,omitempty"`
	CreatedAt               time.Time  `json:"created_at"`
	RotatedAt               *time.Time `json:"rotated_at,omitempty"`
	RevokedAt               *time.Time `json:"revoked_at,omitempty"`
}

type OAuthGrantView struct {
	GrantID     uuid.UUID  `json:"grant_id"`
	ClientID    uuid.UUID  `json:"client_id"`
	ClientLabel string     `json:"client_label"`
	Dynamic     bool       `json:"dynamic"`
	Scopes      []string   `json:"scopes"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
}

type OAuthClientSecretOut struct {
	Client       OAuthClientView `json:"client"`
	ClientSecret string          `json:"client_secret,omitempty" jsonschema:"the generated secret, shown only by this successful create or rotation (omitted for public clients or replays)"`
}

type OAuthClientCreateIn struct {
	AgentID      uuid.UUID `json:"agent_id"`
	Label        string    `json:"label" jsonschema:"what this client is for, at most 200 characters"`
	Scopes       []string  `json:"scopes,omitempty" jsonschema:"a subset of mcp.read and mcp.write; default [mcp.read]"`
	RedirectURIs []string  `json:"redirect_uris,omitempty" jsonschema:"optional HTTPS or loopback HTTP OAuth 2.1 callback URLs; adding one enables authorization_code and refresh_token"`
	Public       bool      `json:"public,omitempty" jsonschema:"create a PKCE public client without a client_secret; requires redirect_uris"`
}

func checkOAuthClientCreate(in OAuthClientCreateIn) error {
	label := strings.TrimSpace(in.Label)
	if label == "" || utf8.RuneCountInString(label) > maxOAuthClientLabel {
		return apperr.Invalid("label is 1 to %d characters", maxOAuthClientLabel).With("field", "label")
	}
	if _, err := oauth.ClientScopes(in.Scopes); err != nil {
		return apperr.Invalid("scopes is a non-empty subset of mcp.read and mcp.write, without duplicates").With("field", "scopes")
	}
	if len(in.RedirectURIs) > 0 {
		if _, err := oauth.ValidateRedirectURIs(in.RedirectURIs); err != nil {
			return apperr.Invalid("redirect_uris must be 1 to 10 unique HTTPS or loopback HTTP URLs without fragments").With("field", "redirect_uris")
		}
	}
	if in.Public && len(in.RedirectURIs) == 0 {
		return apperr.Invalid("a public OAuth client requires at least one redirect_uri").With("field", "redirect_uris")
	}
	return nil
}

func oauthClientView(agentID uuid.UUID, id uuid.UUID, label string, scopes, redirectURIs, grantTypes []string,
	authMethod string, createdBy *uuid.UUID, createdAt time.Time, rotatedAt, revokedAt *time.Time) OAuthClientView {
	return OAuthClientView{
		ClientID:                id,
		AgentActorID:            agentID,
		Label:                   label,
		Scopes:                  append([]string(nil), scopes...),
		RedirectURIs:            append([]string(nil), redirectURIs...),
		GrantTypes:              append([]string(nil), grantTypes...),
		TokenEndpointAuthMethod: authMethod,
		CreatedByActorID:        createdBy,
		CreatedAt:               createdAt,
		RotatedAt:               rotatedAt,
		RevokedAt:               revokedAt,
	}
}

func oauthClientCreate() tool.Tool {
	return tool.Define(tool.Spec[OAuthClientCreateIn, OAuthClientSecretOut]{
		Name: "oauth_client.create",
		Description: "Create an OAuth client for one of your Agent actors, or any agent as a platform administrator. " +
			"With redirect_uris, the client uses OAuth 2.1 authorization_code (PKCE S256) and rotating refresh_token; " +
			"without redirect_uris, it uses client_credentials. Confidential clients show the generated secret once and keep only its SHA-256 hash.",
		Kind: tool.Write, Gate: humanOnly(self), SecretOut: []string{"client_secret"},
		HTTP: tool.Route{Method: "POST", Pattern: "/v1/agents/{agent_id}/oauth-clients"},
		Resolve: func(_ context.Context, _ dbq.Querier, in OAuthClientCreateIn) (tool.Target, error) {
			return oauthClientTarget(in.AgentID), nil
		},
		Check: checkOAuthClientCreate,
		Execute: func(ctx context.Context, ec *tool.ExecCtx, in OAuthClientCreateIn) (OAuthClientSecretOut, error) {
			if _, err := manageableOAuthAgent(ctx, ec.Q, ec.Actor, in.AgentID); err != nil {
				return OAuthClientSecretOut{}, err
			}
			scopes, _ := oauth.ClientScopes(in.Scopes)
			redirects, err := oauth.ValidateRedirectURIs(in.RedirectURIs)
			if err != nil {
				return OAuthClientSecretOut{}, apperr.Invalid("invalid redirect_uris")
			}
			grantTypes := []string{oauth.GrantClientCredentials}
			if len(redirects) > 0 {
				grantTypes = []string{oauth.GrantAuthorizationCode, oauth.GrantRefreshToken}
			}
			authMethod := oauth.AuthMethodClientSecretBasic
			var secretHash *string
			var secretPlain string
			if in.Public {
				authMethod = oauth.AuthMethodNone
			} else {
				secret, err := oauth.NewClientSecret()
				if err != nil {
					return OAuthClientSecretOut{}, err
				}
				secretHash = &secret.Hash
				secretPlain = secret.Value
			}
			id := ids.New()
			label := strings.TrimSpace(in.Label)
			if err := ec.Q.InsertOAuthClient(ctx, dbq.InsertOAuthClientParams{
				ID: id, AgentActorID: &in.AgentID, Label: label, SecretHash: secretHash, Scopes: scopes,
				RedirectUris: redirects, GrantTypes: grantTypes, TokenEndpointAuthMethod: authMethod,
				Dynamic: false, CreatedByActorID: &ec.Actor.ID, CreatedAt: ec.Now,
			}); err != nil {
				return OAuthClientSecretOut{}, err
			}
			return OAuthClientSecretOut{
				Client: oauthClientView(in.AgentID, id, label, scopes, redirects, grantTypes,
					authMethod, &ec.Actor.ID, ec.Now, nil, nil),
				ClientSecret: secretPlain,
			}, nil
		},
	})
}

type OAuthClientAgentIn struct {
	AgentID uuid.UUID `json:"agent_id"`
}

type OAuthClientListOut struct {
	Clients []OAuthClientView `json:"clients"`
	Grants  []OAuthGrantView  `json:"grants"`
}

func oauthClientList() tool.Tool {
	return tool.Define(tool.Spec[OAuthClientAgentIn, OAuthClientListOut]{
		Name: "oauth_client.list",
		Description: "An Agent actor's OAuth clients and authorized OAuth 2.1 grants, newest first, with their labels, " +
			"scopes, redirect URIs and rotation/revocation timestamps. For its owner or a platform administrator.",
		Kind: tool.Read, Gate: humanOnly(self),
		HTTP: tool.Route{Method: "GET", Pattern: "/v1/agents/{agent_id}/oauth-clients"},
		Resolve: func(_ context.Context, _ dbq.Querier, in OAuthClientAgentIn) (tool.Target, error) {
			return oauthClientTarget(in.AgentID), nil
		},
		Query: func(ctx context.Context, rc *tool.ReadCtx, in OAuthClientAgentIn) (OAuthClientListOut, error) {
			if _, err := manageableOAuthAgent(ctx, rc.Q, rc.Actor, in.AgentID); err != nil {
				return OAuthClientListOut{}, err
			}
			rows, err := rc.Q.ListOAuthClientsForAgent(ctx, &in.AgentID)
			if err != nil {
				return OAuthClientListOut{}, err
			}
			grantsRows, err := rc.Q.ListOAuthGrantsForAgent(ctx, in.AgentID)
			if err != nil {
				return OAuthClientListOut{}, err
			}
			out := OAuthClientListOut{
				Clients: make([]OAuthClientView, 0, len(rows)),
				Grants:  make([]OAuthGrantView, 0, len(grantsRows)),
			}
			for _, r := range rows {
				out.Clients = append(out.Clients, oauthClientView(in.AgentID, r.ID, r.Label, r.Scopes,
					r.RedirectUris, r.GrantTypes, r.TokenEndpointAuthMethod, r.CreatedByActorID,
					r.CreatedAt, r.RotatedAt, r.RevokedAt))
			}
			for _, g := range grantsRows {
				revokedAt := g.RevokedAt
				if revokedAt == nil {
					revokedAt = g.ClientRevokedAt
				}
				out.Grants = append(out.Grants, OAuthGrantView{
					GrantID: g.GrantID, ClientID: g.ClientID, ClientLabel: g.ClientLabel,
					Dynamic: g.ClientDynamic, Scopes: append([]string(nil), g.Scopes...),
					CreatedAt: g.CreatedAt, ExpiresAt: g.ExpiresAt, RevokedAt: revokedAt,
				})
			}
			return out, nil
		},
	})
}

type OAuthClientIDIn struct {
	AgentID  uuid.UUID `json:"agent_id"`
	ClientID uuid.UUID `json:"client_id" jsonschema:"the client_id or grant_id to act on"`
}

func oauthClientRotate() tool.Tool {
	return tool.Define(tool.Spec[OAuthClientIDIn, OAuthClientSecretOut]{
		Name: "oauth_client.rotate",
		Description: "Rotate a confidential OAuth client's secret: the old secret and every outstanding code, refresh " +
			"token and access token of that client stop working in the same transaction. The new secret is returned once.",
		Kind: tool.Write, Gate: humanOnly(self), SecretOut: []string{"client_secret"},
		HTTP: tool.Route{Method: "POST", Pattern: "/v1/agents/{agent_id}/oauth-clients/{client_id}/rotate"},
		Resolve: func(_ context.Context, _ dbq.Querier, in OAuthClientIDIn) (tool.Target, error) {
			return oauthClientTarget(in.AgentID), nil
		},
		Execute: func(ctx context.Context, ec *tool.ExecCtx, in OAuthClientIDIn) (OAuthClientSecretOut, error) {
			if _, err := manageableOAuthAgent(ctx, ec.Q, ec.Actor, in.AgentID); err != nil {
				return OAuthClientSecretOut{}, err
			}
			client, err := ec.Q.GetOAuthClientForAgent(ctx, dbq.GetOAuthClientForAgentParams{
				ID: in.ClientID, AgentActorID: &in.AgentID,
			})
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && client.RevokedAt != nil) {
				return OAuthClientSecretOut{}, apperr.Missing("no such live OAuth client of this agent")
			}
			if err != nil {
				return OAuthClientSecretOut{}, err
			}
			if client.TokenEndpointAuthMethod == oauth.AuthMethodNone {
				return OAuthClientSecretOut{}, apperr.Precondition("public OAuth clients have no secret to rotate")
			}
			secret, err := oauth.NewClientSecret()
			if err != nil {
				return OAuthClientSecretOut{}, err
			}
			n, err := ec.Q.RotateOAuthClientSecret(ctx, dbq.RotateOAuthClientSecretParams{
				ID: in.ClientID, AgentActorID: &in.AgentID, SecretHash: &secret.Hash, RotatedAt: &ec.Now,
			})
			if err != nil {
				return OAuthClientSecretOut{}, err
			}
			if n == 0 {
				return OAuthClientSecretOut{}, apperr.Missing("no such live OAuth client of this agent")
			}
			if err := ec.Q.RevokeOAuthAuthorizationCodesForClient(ctx, dbq.RevokeOAuthAuthorizationCodesForClientParams{
				ClientID: in.ClientID, RevokedAt: &ec.Now,
			}); err != nil {
				return OAuthClientSecretOut{}, err
			}
			if err := ec.Q.RevokeOAuthRefreshTokensForClient(ctx, dbq.RevokeOAuthRefreshTokensForClientParams{
				ClientID: in.ClientID, RevokedAt: &ec.Now,
			}); err != nil {
				return OAuthClientSecretOut{}, err
			}
			if err := ec.Q.RevokeOAuthAccessTokensForClient(ctx, dbq.RevokeOAuthAccessTokensForClientParams{
				ClientID: in.ClientID, RevokedAt: &ec.Now,
			}); err != nil {
				return OAuthClientSecretOut{}, err
			}
			return OAuthClientSecretOut{
				Client: oauthClientView(in.AgentID, client.ID, client.Label, client.Scopes,
					client.RedirectUris, client.GrantTypes, client.TokenEndpointAuthMethod,
					client.CreatedByActorID, client.CreatedAt, &ec.Now, nil),
				ClientSecret: secret.Value,
			}, nil
		},
	})
}

func oauthClientRevoke() tool.Tool {
	return tool.Define(tool.Spec[OAuthClientIDIn, OK]{
		Name: "oauth_client.revoke",
		Description: "Revoke an OAuth client or an authorized OAuth 2.1 grant (by client_id or grant_id): every " +
			"secret, authorization code, refresh token and access token stops working in the same transaction.",
		Kind: tool.Write, Gate: humanOnly(self),
		HTTP: tool.Route{Method: "POST", Pattern: "/v1/agents/{agent_id}/oauth-clients/{client_id}/revoke"},
		Resolve: func(_ context.Context, _ dbq.Querier, in OAuthClientIDIn) (tool.Target, error) {
			return oauthClientTarget(in.AgentID), nil
		},
		Execute: func(ctx context.Context, ec *tool.ExecCtx, in OAuthClientIDIn) (OK, error) {
			if _, err := manageableOAuthAgent(ctx, ec.Q, ec.Actor, in.AgentID); err != nil {
				return OK{}, err
			}
			n, err := ec.Q.RevokeOAuthClient(ctx, dbq.RevokeOAuthClientParams{
				ID: in.ClientID, AgentActorID: &in.AgentID, RevokedAt: &ec.Now,
			})
			if err != nil {
				return OK{}, err
			}
			if n > 0 {
				if err := ec.Q.RevokeOAuthAuthorizationCodesForClient(ctx, dbq.RevokeOAuthAuthorizationCodesForClientParams{
					ClientID: in.ClientID, RevokedAt: &ec.Now,
				}); err != nil {
					return OK{}, err
				}
				if err := ec.Q.RevokeOAuthRefreshTokensForClient(ctx, dbq.RevokeOAuthRefreshTokensForClientParams{
					ClientID: in.ClientID, RevokedAt: &ec.Now,
				}); err != nil {
					return OK{}, err
				}
				if err := ec.Q.RevokeOAuthAccessTokensForClient(ctx, dbq.RevokeOAuthAccessTokensForClientParams{
					ClientID: in.ClientID, RevokedAt: &ec.Now,
				}); err != nil {
					return OK{}, err
				}
				return OK{OK: true}, nil
			}
			rn, err := ec.Q.RevokeOAuthGrantRefreshTokensForAgent(ctx, dbq.RevokeOAuthGrantRefreshTokensForAgentParams{
				GrantID: in.ClientID, AgentActorID: in.AgentID, RevokedAt: &ec.Now,
			})
			if err != nil {
				return OK{}, err
			}
			an, err := ec.Q.RevokeOAuthGrantAccessTokensForAgent(ctx, dbq.RevokeOAuthGrantAccessTokensForAgentParams{
				GrantID: &in.ClientID, AgentActorID: in.AgentID, RevokedAt: &ec.Now,
			})
			if err != nil {
				return OK{}, err
			}
			if rn == 0 && an == 0 {
				return OK{}, apperr.Missing("no such live OAuth client or grant of this agent")
			}
			return OK{OK: true}, nil
		},
	})
}
