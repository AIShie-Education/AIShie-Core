package tools_test

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/AIShie-Education/AIShie-Core/internal/apperr"
	"github.com/AIShie-Education/AIShie-Core/internal/oauth"
	"github.com/AIShie-Education/AIShie-Core/internal/testkit"
	"github.com/AIShie-Education/AIShie-Core/internal/tools"
)

func TestOAuthClientAdministrationIsOwnerOrAdminAndSecretOnce(t *testing.T) {
	b := build(t)
	agent := b.agent(t, b.yuki, "External MCP")
	args := m{"agent_id": agent, "label": "Editor integration"}
	first := b.MustCall(b.yuki, "oauth_client.create", args, "oauth-create")
	created := testkit.Result[tools.OAuthClientSecretOut](t, first)
	secret := created.ClientSecret
	if !strings.HasPrefix(secret, "aisoc_") || created.Client.AgentActorID != agent || created.Client.ClientID.String() == "" ||
		len(created.Client.Scopes) != 1 || created.Client.Scopes[0] != "mcp.read" {
		t.Fatalf("created client: %+v", created)
	}
	// A replay is the same action but cannot reveal the secret again.
	replay := b.MustCall(b.yuki, "oauth_client.create", args, "oauth-create")
	if !replay.Replayed || testkit.Result[tools.OAuthClientSecretOut](t, replay).ClientSecret != "" {
		t.Fatalf("create replay revealed the secret: %+v", replay)
	}
	var actionResult string
	if err := b.Pool.QueryRow(t.Context(), `SELECT result::text FROM action WHERE id = $1`, first.ActionID).Scan(&actionResult); err != nil {
		t.Fatal(err)
	}
	var storedHash string
	if err := b.Pool.QueryRow(t.Context(), `SELECT secret_hash FROM oauth_client WHERE id = $1`, created.Client.ClientID).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(actionResult, secret) || strings.Contains(storedHash, secret) || !strings.HasPrefix(storedHash, "sha256:") {
		t.Fatal("the client secret was stored or recorded in plaintext")
	}

	listCall := b.do(t, b.yuki, "oauth_client.list", m{"agent_id": agent})
	listed := testkit.Result[tools.OAuthClientListOut](t, listCall)
	if len(listed.Clients) != 1 || listed.Clients[0].ClientID != created.Client.ClientID {
		t.Fatalf("owner's clients: %+v", listed)
	}
	if strings.Contains(string(listCall.Result), secret) {
		t.Fatal("list revealed the secret")
	}

	for name, call := range map[string]struct {
		tool string
		args m
	}{
		"create": {"oauth_client.create", m{"agent_id": agent, "label": "Not yours"}},
		"list":   {"oauth_client.list", m{"agent_id": agent}},
		"rotate": {"oauth_client.rotate", m{"agent_id": agent, "client_id": created.Client.ClientID}},
		"revoke": {"oauth_client.revoke", m{"agent_id": agent, "client_id": created.Client.ClientID}},
	} {
		t.Run("non-owner "+name, func(t *testing.T) {
			b.try(t, b.ken, call.tool, call.args, apperr.NotFound)
		})
	}

	// A platform administrator manages an unowned agent too; an Agent id is
	// required, not a human actor's.
	admin := testkit.Result[tools.OAuthClientSecretOut](t, b.do(t, b.admin, "oauth_client.create",
		m{"agent_id": b.tutor, "label": "Administrator's client", "scopes": []string{"mcp.read", "mcp.write"}}))
	if admin.Client.AgentActorID != b.tutor || len(admin.Client.Scopes) != 2 {
		t.Fatalf("administrator's client: %+v", admin)
	}
	b.try(t, b.admin, "oauth_client.create", m{"agent_id": b.yuki, "label": "Not an agent"}, apperr.NotFound)
}

func TestOAuthClientRotationAndRevocationInvalidateSecretsAndTokens(t *testing.T) {
	b := build(t)
	agent := b.agent(t, b.yuki, "External MCP")
	created := testkit.Result[tools.OAuthClientSecretOut](t, b.do(t, b.yuki, "oauth_client.create",
		m{"agent_id": agent, "label": "Editor", "scopes": []string{"mcp.read", "mcp.write"}}))
	svc := oauth.NewService(b.Pool)
	oldToken, err := svc.IssueToken(t.Context(), created.Client.ClientID, created.ClientSecret, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	rotateArgs := m{"agent_id": agent, "client_id": created.Client.ClientID}
	rotatedCall := b.MustCall(b.yuki, "oauth_client.rotate", rotateArgs, "rotate-oauth")
	rotated := testkit.Result[tools.OAuthClientSecretOut](t, rotatedCall)
	if rotated.ClientSecret == created.ClientSecret || !strings.HasPrefix(rotated.ClientSecret, "aisoc_") || rotated.Client.RotatedAt == nil {
		t.Fatalf("rotation: %+v", rotated)
	}
	if replay := b.MustCall(b.yuki, "oauth_client.rotate", rotateArgs, "rotate-oauth"); !replay.Replayed ||
		testkit.Result[tools.OAuthClientSecretOut](t, replay).ClientSecret != "" {
		t.Fatalf("rotation replay revealed the new secret: %+v", replay)
	}
	if _, err := svc.IssueToken(t.Context(), created.Client.ClientID, created.ClientSecret, nil, "", ""); !errors.Is(err, oauth.ErrInvalidClient) {
		t.Fatalf("old secret after rotation: %v", err)
	}
	if _, err := svc.Authenticate(t.Context(), oldToken.Value); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("old access token after rotation: %v", err)
	}
	newToken, err := svc.IssueToken(t.Context(), created.Client.ClientID, rotated.ClientSecret, nil, "", "")
	if err != nil {
		t.Fatalf("new secret after rotation: %v", err)
	}

	b.do(t, b.yuki, "oauth_client.revoke", rotateArgs)
	if _, err := svc.Authenticate(t.Context(), newToken.Value); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("access token after client revocation: %v", err)
	}
	if _, err := svc.IssueToken(t.Context(), created.Client.ClientID, rotated.ClientSecret, nil, "", ""); !errors.Is(err, oauth.ErrInvalidClient) {
		t.Fatalf("secret after client revocation: %v", err)
	}
	b.try(t, b.yuki, "oauth_client.rotate", rotateArgs, apperr.NotFound)
	b.try(t, b.yuki, "oauth_client.revoke", rotateArgs, apperr.NotFound)

	for _, value := range []string{created.ClientSecret, rotated.ClientSecret, oldToken.Value, newToken.Value} {
		var leaked bool
		if err := b.Pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM action WHERE result::text LIKE '%' || $1 || '%' OR payload::text LIKE '%' || $1 || '%')`, value).Scan(&leaked); err != nil {
			t.Fatal(err)
		}
		if leaked {
			t.Fatal("a secret or access token reached the action log")
		}
	}
}

func TestOAuthClientScopeValidationRecordsNothing(t *testing.T) {
	b := build(t)
	agent := b.agent(t, b.yuki, "External MCP")
	before := b.Count(`SELECT count(*) FROM action`)
	for _, scopes := range [][]string{{}, {"mcp.read", "mcp.read"}, {"course.admin"}, {"mcp.read", "course.admin"}} {
		b.try(t, b.yuki, "oauth_client.create", m{"agent_id": agent, "label": "Bad scopes", "scopes": scopes}, apperr.InvalidArgument)
	}
	if after := b.Count(`SELECT count(*) FROM action`); after != before {
		t.Fatalf("invalid scopes recorded actions: before %d, after %d", before, after)
	}
	created := testkit.Result[tools.OAuthClientSecretOut](t, b.do(t, b.yuki, "oauth_client.create",
		m{"agent_id": agent, "label": "Write only", "scopes": []string{"mcp.write"}}))
	if len(created.Client.Scopes) != 1 || created.Client.Scopes[0] != "mcp.write" {
		t.Fatalf("write-only client: %+v", created)
	}
}

func TestOAuth21ClientsRedirectValidationAndDCRGrantRevocation(t *testing.T) {
	b := build(t)
	agent := b.agent(t, b.yuki, "Gemini MCP Agent")

	// Reject bad redirect_uri and public client without redirect_uris before recording actions.
	b.try(t, b.yuki, "oauth_client.create", m{
		"agent_id": agent, "label": "Insecure", "redirect_uris": []string{"http://example.com/cb"},
	}, apperr.InvalidArgument)
	b.try(t, b.yuki, "oauth_client.create", m{
		"agent_id": agent, "label": "No callbacks", "public": true,
	}, apperr.InvalidArgument)

	// Confidential pre-registered OAuth 2.1 client with redirect URI.
	conf := testkit.Result[tools.OAuthClientSecretOut](t, b.do(t, b.yuki, "oauth_client.create", m{
		"agent_id":      agent,
		"label":         "Gemini Enterprise",
		"scopes":        []string{"mcp.read", "mcp.write"},
		"redirect_uris": []string{"https://vertexaisearch.cloud.google.com/oauth-redirect"},
	}))
	if conf.ClientSecret == "" || len(conf.Client.RedirectURIs) != 1 || conf.Client.GrantTypes[0] != "authorization_code" {
		t.Fatalf("confidential OAuth 2.1 client: %+v", conf)
	}

	// Public client has no secret and cannot rotate.
	pub := testkit.Result[tools.OAuthClientSecretOut](t, b.do(t, b.yuki, "oauth_client.create", m{
		"agent_id": agent, "label": "Public CLI", "public": true,
		"redirect_uris": []string{"http://127.0.0.1/callback"},
	}))
	if pub.ClientSecret != "" || pub.Client.TokenEndpointAuthMethod != "none" {
		t.Fatalf("public OAuth 2.1 client: %+v", pub)
	}
	b.try(t, b.yuki, "oauth_client.rotate", m{"agent_id": agent, "client_id": pub.Client.ClientID}, apperr.FailedPrecondition)

	// Dynamic client grant appears in oauth_client.list and can be revoked by grant_id.
	svc := oauth.NewService(b.Pool)
	reg, err := svc.RegisterDynamicClient(t.Context(), oauth.RegisterInput{
		ClientName: "Claude Desktop", RedirectURIs: []string{"https://claude.ai/api/mcp/auth_callback"},
		TokenEndpointAuthMethod: oauth.AuthMethodNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	verifier := "tools-grant-revocation-verifier-0123456789-abcdef"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	q := oauth.AuthorizeQuery{
		ResponseType: "code", ClientID: reg.ClientID, RedirectURI: reg.RedirectURIs[0],
		CodeChallenge: challenge, CodeChallengeMethod: "S256", Scope: "mcp.read",
	}
	redirected, err := svc.CreateAuthorizationCode(t.Context(), b.yuki, false, oauth.AuthorizeDecision{
		Query: q, Approve: true, AgentID: &agent, Scopes: []string{oauth.ScopeRead},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(redirected)
	grant, err := svc.ExchangeAuthorizationCode(t.Context(), oauth.CodeExchangeInput{
		ClientID: reg.ClientID, Code: parsed.Query().Get("code"), RedirectURI: reg.RedirectURIs[0], CodeVerifier: verifier,
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	listed := testkit.Result[tools.OAuthClientListOut](t, b.do(t, b.yuki, "oauth_client.list", m{"agent_id": agent}))
	if len(listed.Clients) != 2 || len(listed.Grants) != 1 || listed.Grants[0].ClientLabel != "Claude Desktop" || listed.Grants[0].RevokedAt != nil {
		t.Fatalf("unexpected list output: %+v", listed)
	}
	b.do(t, b.yuki, "oauth_client.revoke", m{"agent_id": agent, "client_id": listed.Grants[0].GrantID})
	if _, err := svc.Authenticate(t.Context(), grant.AccessToken); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("grant token survived revoke: %v", err)
	}
	// Second revoke reports NotFound.
	b.try(t, b.yuki, "oauth_client.revoke", m{"agent_id": agent, "client_id": listed.Grants[0].GrantID}, apperr.NotFound)
}
