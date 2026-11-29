package oauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AIShie-Education/AIShie-Core/internal/db"
	"github.com/AIShie-Education/AIShie-Core/internal/db/dbq"
	"github.com/AIShie-Education/AIShie-Core/internal/ids"
	"github.com/AIShie-Education/AIShie-Core/internal/oauth"
	"github.com/AIShie-Education/AIShie-Core/internal/testkit"
)

func TestSecretsAreOpaqueRandomAndHashed(t *testing.T) {
	client, err := oauth.NewClientSecret()
	if err != nil {
		t.Fatal(err)
	}
	access, err := oauth.NewAccessToken()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(client.Value, "aisoc_") || !strings.HasPrefix(access.Value, "aiso_") ||
		client.Value == access.Value || strings.Contains(client.Hash, client.Value) || strings.Contains(access.Hash, access.Value) ||
		!strings.HasPrefix(client.Hash, "sha256:") || !oauth.ShapedAccessToken(access.Value) || oauth.ShapedAccessToken(client.Value) {
		t.Fatalf("secret shapes: client=%+v access=%+v", client, access)
	}
	if !oauth.MatchesClientSecret(client.Value, client.Hash) || oauth.MatchesClientSecret(client.Value+"x", client.Hash) {
		t.Fatal("constant-time secret verification accepted the wrong secret")
	}
}

func TestScopesAreDefaultsCanonicalAndSubsetOnly(t *testing.T) {
	if got, err := oauth.ClientScopes(nil); err != nil || !reflect.DeepEqual(got, []string{oauth.ScopeRead}) {
		t.Fatalf("default scopes: %v %v", got, err)
	}
	for _, invalid := range [][]string{{}, {oauth.ScopeRead, oauth.ScopeRead}, {"course.admin"}, {oauth.ScopeRead, "course.admin"}} {
		if _, err := oauth.ClientScopes(invalid); !errors.Is(err, oauth.ErrInvalidScope) {
			t.Errorf("client scopes %v: %v", invalid, err)
		}
	}
	client := []string{oauth.ScopeRead, oauth.ScopeWrite}
	for _, tc := range []struct {
		requested []string
		want      []string
	}{
		{nil, client},
		{oauth.ParseScope(""), client},
		{oauth.ParseScope("mcp.write"), []string{oauth.ScopeWrite}},
		{oauth.ParseScope("mcp.write mcp.read"), client},
	} {
		got, err := oauth.RequestedScopes(tc.requested, client)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("requested %v: %v %v, want %v", tc.requested, got, err, tc.want)
		}
	}
	for _, invalid := range [][]string{{}, {oauth.ScopeRead, oauth.ScopeRead}, {"course.admin"}} {
		if _, err := oauth.RequestedScopes(invalid, client); !errors.Is(err, oauth.ErrInvalidScope) {
			t.Errorf("requested scopes %v: %v", invalid, err)
		}
	}
	if _, err := oauth.RequestedScopes([]string{oauth.ScopeWrite}, []string{oauth.ScopeRead}); !errors.Is(err, oauth.ErrInvalidScope) {
		t.Fatalf("write escaped a read-only client: %v", err)
	}
}

type oauthWorld struct {
	*testkit.World
	service *oauth.Service
	owner   uuid.UUID
	agent   uuid.UUID
	client  uuid.UUID
	secret  oauth.Secret
	now     time.Time
}

func newOAuthWorld(t *testing.T) *oauthWorld {
	t.Helper()
	w := testkit.NewWorld(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	owner := w.Actor("human", "Owner")
	agent := w.OwnedAgent(owner, "MCP agent")
	secret, err := oauth.NewClientSecret()
	if err != nil {
		t.Fatal(err)
	}
	client := ids.New()
	if err := w.Q.InsertOAuthClient(context.Background(), dbq.InsertOAuthClientParams{
		ID: client, AgentActorID: &agent, Label: "Test client", SecretHash: &secret.Hash,
		Scopes: []string{oauth.ScopeRead, oauth.ScopeWrite}, RedirectUris: []string{},
		GrantTypes: []string{oauth.GrantClientCredentials}, TokenEndpointAuthMethod: oauth.AuthMethodClientSecretBasic,
		CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	svc := oauth.NewService(w.Pool)
	out := &oauthWorld{World: w, service: svc, owner: owner, agent: agent, client: client, secret: secret, now: now}
	svc.SetClock(func() time.Time { return out.now })
	return out
}

func TestTokenLifecycleChecksAgentOwnerRevocationAndExpiry(t *testing.T) {
	w := newOAuthWorld(t)
	ctx := context.Background()
	issued, err := w.service.IssueToken(ctx, w.client, w.secret.Value, nil, "https://lms.example.edu/mcp", "https://lms.example.edu/mcp")
	if err != nil || !oauth.ShapedAccessToken(issued.Value) || !issued.ExpiresAt.Equal(w.now.Add(10*time.Minute)) {
		t.Fatalf("issue: %+v %v", issued, err)
	}
	info, err := w.service.Authenticate(ctx, issued.Value)
	if err != nil || info.AgentActorID != w.agent || info.ClientID != w.client || info.TokenID == uuid.Nil ||
		!reflect.DeepEqual(info.Scopes, []string{oauth.ScopeRead, oauth.ScopeWrite}) {
		t.Fatalf("authenticate: %+v %v", info, err)
	}
	var stored string
	if err := w.Pool.QueryRow(ctx, `SELECT token_hash FROM oauth_access_token WHERE id = $1`, info.TokenID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, issued.Value) || !strings.HasPrefix(stored, "sha256:") {
		t.Fatalf("the token itself was stored: %q", stored)
	}
	if _, err := w.service.IssueToken(ctx, w.client, w.secret.Value, nil, "https://elsewhere.example/mcp", "https://lms.example.edu/mcp"); !errors.Is(err, oauth.ErrInvalidGrant) {
		t.Fatalf("wrong resource: %v", err)
	}
	if _, err := w.service.IssueToken(ctx, w.client, "wrong", nil, "", ""); !errors.Is(err, oauth.ErrInvalidClient) {
		t.Fatalf("wrong secret: %v", err)
	}

	// owner_suspended matches agent_runtime.issue_token, both for a new token
	// and for one already issued.
	w.Exec(`UPDATE actor SET status = 'suspended' WHERE id = $1`, w.owner)
	if _, err := w.service.IssueToken(ctx, w.client, w.secret.Value, nil, "", ""); !errors.Is(err, oauth.ErrInvalidClient) {
		t.Fatalf("suspended owner issuing: %v", err)
	}
	if _, err := w.service.Authenticate(ctx, issued.Value); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("suspended owner authenticating: %v", err)
	}
	w.Exec(`UPDATE actor SET status = 'active' WHERE id = $1`, w.owner)
	if _, err := w.service.Authenticate(ctx, issued.Value); err != nil {
		t.Fatalf("owner reactivation did not restore the token: %v", err)
	}
	w.Exec(`UPDATE actor SET status = 'suspended' WHERE id = $1`, w.agent)
	if _, err := w.service.IssueToken(ctx, w.client, w.secret.Value, nil, "", ""); !errors.Is(err, oauth.ErrInvalidClient) {
		t.Fatalf("suspended agent issuing: %v", err)
	}
	if _, err := w.service.Authenticate(ctx, issued.Value); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("suspended agent authenticating: %v", err)
	}
	w.Exec(`UPDATE actor SET status = 'active' WHERE id = $1`, w.agent)

	w.now = w.now.Add(10*time.Minute + time.Nanosecond)
	if _, err := w.service.Authenticate(ctx, issued.Value); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("expired token: %v", err)
	}
}

func TestRotationAndIssueSerializeWithoutLeavingAnOldTokenValid(t *testing.T) {
	w := newOAuthWorld(t)
	ctx := context.Background()
	for i := range 12 {
		rotated, err := oauth.NewClientSecret()
		if err != nil {
			t.Fatal(err)
		}
		type issueResult struct {
			token oauth.IssuedToken
			err   error
		}
		issued := make(chan issueResult, 1)
		rotatedDone := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Go(func() {
			token, err := w.service.IssueToken(ctx, w.client, w.secret.Value, nil, "", "")
			issued <- issueResult{token, err}
		})
		wg.Go(func() {
			rotatedDone <- db.InTx(ctx, w.Pool, func(tx pgx.Tx) error {
				q := dbq.New(tx)
				if _, err := q.RotateOAuthClientSecret(ctx, dbq.RotateOAuthClientSecretParams{ID: w.client,
					AgentActorID: &w.agent, SecretHash: &rotated.Hash, RotatedAt: &w.now}); err != nil {
					return err
				}
				return q.RevokeOAuthAccessTokensForClient(ctx, dbq.RevokeOAuthAccessTokensForClientParams{
					ClientID: w.client, RevokedAt: &w.now})
			})
		})
		wg.Wait()
		result, rotateErr := <-issued, <-rotatedDone
		if rotateErr != nil {
			t.Fatalf("rotation %d: %v", i, rotateErr)
		}
		if result.err != nil && !errors.Is(result.err, oauth.ErrInvalidClient) {
			t.Fatalf("issue %d: %v", i, result.err)
		}
		if result.err == nil {
			if _, err := w.service.Authenticate(ctx, result.token.Value); !errors.Is(err, oauth.ErrInvalidToken) {
				t.Fatalf("issue %d survived rotation: %v", i, err)
			}
		}
		w.secret = rotated
		// The new secret works after either ordering, proving the test made
		// progress rather than merely refusing every issue.
		next, err := w.service.IssueToken(ctx, w.client, w.secret.Value, nil, "", "")
		if err != nil {
			t.Fatalf("new secret %d: %v", i, err)
		}
		if _, err := w.service.Authenticate(ctx, next.Value); err != nil {
			t.Fatalf("new token %d: %v", i, err)
		}
	}
}

func pkcePair(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestRedirectURIAndPKCEValidation(t *testing.T) {
	good := []string{
		"https://vertexaisearch.cloud.google.com/oauth-redirect",
		"http://127.0.0.1/callback",
		"http://[::1]:4321/cb",
		"http://localhost:8080/oauth",
	}
	if got, err := oauth.ValidateRedirectURIs(good); err != nil || len(got) != len(good) {
		t.Fatalf("valid redirect URIs rejected: %v %v", got, err)
	}
	for _, bad := range []string{
		"",
		"http://example.com/cb",
		"javascript:alert(1)",
		"https://app.example/cb#frag",
		"https://user:pass@app.example/cb",
	} {
		if _, err := oauth.ValidateRedirectURI(bad); !errors.Is(err, oauth.ErrInvalidRedirectURI) {
			t.Errorf("bad redirect URI %q accepted: %v", bad, err)
		}
	}
	if !oauth.MatchRedirectURI("http://127.0.0.1:54321/callback", []string{"http://127.0.0.1/callback"}) {
		t.Fatal("loopback ephemeral port did not match portless registration")
	}
	if oauth.MatchRedirectURI("http://127.0.0.1:54321/callback", []string{"http://127.0.0.1:9999/callback"}) {
		t.Fatal("loopback wrong port matched explicit registered port")
	}
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789._~-ABCDE"
	challenge := pkcePair(verifier)
	if !oauth.VerifyPKCES256(verifier, challenge) || oauth.VerifyPKCES256(verifier+"x", challenge) {
		t.Fatal("PKCE S256 verification failed")
	}
}

func TestOAuth21AuthorizationCodePKCERefreshRotationAndReplayRevocation(t *testing.T) {
	w := newOAuthWorld(t)
	ctx := context.Background()
	canonical := "https://lms.example.edu/mcp"

	reg, err := w.service.RegisterDynamicClient(ctx, oauth.RegisterInput{
		ClientName:              "Gemini CLI",
		RedirectURIs:            []string{"http://127.0.0.1/callback"},
		TokenEndpointAuthMethod: oauth.AuthMethodNone,
	})
	if err != nil || reg.ClientSecret != "" || reg.TokenEndpointAuthMethod != oauth.AuthMethodNone {
		t.Fatalf("register public DCR: %+v %v", reg, err)
	}
	if _, err := w.service.RegisterDynamicClient(ctx, oauth.RegisterInput{
		ClientName:   "Disallowed M2M",
		RedirectURIs: []string{"https://app.example/cb"},
		GrantTypes:   []string{oauth.GrantClientCredentials},
	}); !errors.Is(err, oauth.ErrInvalidClientMetadata) {
		t.Fatalf("DCR accepted client_credentials: %v", err)
	}

	verifier := "verifier-with-enough-entropy-0123456789-abcdef"
	challenge := pkcePair(verifier)
	redirectURI := "http://127.0.0.1:51234/callback"
	q := oauth.AuthorizeQuery{
		ResponseType: "code", ClientID: reg.ClientID, RedirectURI: redirectURI,
		CodeChallenge: challenge, CodeChallengeMethod: "S256",
		Scope: "mcp.read mcp.write", State: "xyz", Resource: canonical,
	}
	preview, err := w.service.InspectAuthorization(ctx, w.owner, false, q, canonical)
	if err != nil || preview.BoundAgent != nil || len(preview.EligibleAgents) != 1 || preview.EligibleAgents[0].ActorID != w.agent {
		t.Fatalf("preview: %+v %v", preview, err)
	}

	otherHuman := w.Actor("human", "Other")
	if _, err := w.service.CreateAuthorizationCode(ctx, otherHuman, false, oauth.AuthorizeDecision{
		Query: q, Approve: true, AgentID: &w.agent, Scopes: []string{oauth.ScopeRead},
	}, canonical); !errors.Is(err, oauth.ErrAccessDenied) {
		t.Fatalf("non-owner authorized agent: %v", err)
	}

	redirected, err := w.service.CreateAuthorizationCode(ctx, w.owner, false, oauth.AuthorizeDecision{
		Query: q, Approve: true, AgentID: &w.agent, Scopes: []string{oauth.ScopeRead, oauth.ScopeWrite},
	}, canonical)
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	parsed, _ := url.Parse(redirected)
	code := parsed.Query().Get("code")
	if !oauth.ShapedAuthCode(code) || parsed.Query().Get("state") != "xyz" {
		t.Fatalf("unexpected redirect %q", redirected)
	}

	if _, err := w.service.ExchangeAuthorizationCode(ctx, oauth.CodeExchangeInput{
		ClientID: reg.ClientID, Code: code, RedirectURI: redirectURI, CodeVerifier: "wrong-verifier-0123456789-0123456789-0123456789", Resource: canonical,
	}, canonical); !errors.Is(err, oauth.ErrInvalidGrant) {
		t.Fatalf("wrong PKCE verifier accepted: %v", err)
	}

	grant1, err := w.service.ExchangeAuthorizationCode(ctx, oauth.CodeExchangeInput{
		ClientID: reg.ClientID, Code: code, RedirectURI: redirectURI, CodeVerifier: verifier, Resource: canonical,
	}, canonical)
	if err != nil || !oauth.ShapedAccessToken(grant1.AccessToken) || !oauth.ShapedRefreshToken(grant1.RefreshToken) {
		t.Fatalf("code exchange: %+v %v", grant1, err)
	}
	if _, err := w.service.Authenticate(ctx, grant1.AccessToken); err != nil {
		t.Fatalf("authenticate exchanged token: %v", err)
	}

	// Rotating refresh token works once.
	grant2, err := w.service.RefreshAccessToken(ctx, oauth.RefreshInput{
		ClientID: reg.ClientID, RefreshToken: grant1.RefreshToken, Resource: canonical,
	}, canonical)
	if err != nil || grant2.AccessToken == grant1.AccessToken || grant2.RefreshToken == grant1.RefreshToken {
		t.Fatalf("refresh rotation: %+v %v", grant2, err)
	}

	// Replaying the already-used authorization code revokes the whole grant family!
	if _, err := w.service.ExchangeAuthorizationCode(ctx, oauth.CodeExchangeInput{
		ClientID: reg.ClientID, Code: code, RedirectURI: redirectURI, CodeVerifier: verifier, Resource: canonical,
	}, canonical); !errors.Is(err, oauth.ErrInvalidGrant) {
		t.Fatalf("code replay: %v", err)
	}
	if _, err := w.service.Authenticate(ctx, grant2.AccessToken); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("access token survived code replay revocation: %v", err)
	}
	if _, err := w.service.RefreshAccessToken(ctx, oauth.RefreshInput{
		ClientID: reg.ClientID, RefreshToken: grant2.RefreshToken, Resource: canonical,
	}, canonical); !errors.Is(err, oauth.ErrInvalidGrant) {
		t.Fatalf("refresh token survived code replay revocation: %v", err)
	}
}

func TestRefreshTokenReplayRevokesGrantFamilyAndRFC7009Revoke(t *testing.T) {
	w := newOAuthWorld(t)
	ctx := context.Background()
	canonical := "https://lms.example.edu/mcp"

	// Part A: Confidential clients keep their sender-constrained refresh token reusable
	// across concurrent workers (e.g. Google Gemini Cloud MCP) until revoked or expired.
	reg, err := w.service.RegisterDynamicClient(ctx, oauth.RegisterInput{
		ClientName:              "Gemini Enterprise",
		RedirectURIs:            []string{"https://vertexaisearch.cloud.google.com/oauth-redirect"},
		TokenEndpointAuthMethod: oauth.AuthMethodClientSecretPost,
	})
	if err != nil || reg.ClientSecret == "" {
		t.Fatalf("register confidential DCR: %+v %v", reg, err)
	}
	verifier := "confidential-pkce-verifier-0123456789-abcdef-ghijk"
	q := oauth.AuthorizeQuery{
		ResponseType: "code", ClientID: reg.ClientID,
		RedirectURI:   "https://vertexaisearch.cloud.google.com/oauth-redirect",
		CodeChallenge: pkcePair(verifier), CodeChallengeMethod: "S256",
		Scope: "mcp.read", Resource: canonical,
	}
	redirected, err := w.service.CreateAuthorizationCode(ctx, w.owner, false, oauth.AuthorizeDecision{
		Query: q, Approve: true, AgentID: &w.agent, Scopes: []string{oauth.ScopeRead},
	}, canonical)
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	parsed, _ := url.Parse(redirected)
	grant1, err := w.service.ExchangeAuthorizationCode(ctx, oauth.CodeExchangeInput{
		ClientID: reg.ClientID, Secret: reg.ClientSecret, Code: parsed.Query().Get("code"),
		RedirectURI: q.RedirectURI, CodeVerifier: verifier, Resource: canonical,
	}, canonical)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	grant2, err := w.service.RefreshAccessToken(ctx, oauth.RefreshInput{
		ClientID: reg.ClientID, Secret: reg.ClientSecret, RefreshToken: grant1.RefreshToken, Resource: canonical,
	}, canonical)
	if err != nil || grant2.RefreshToken != grant1.RefreshToken || grant2.AccessToken == grant1.AccessToken {
		t.Fatalf("first confidential refresh: %+v %v", grant2, err)
	}
	// Concurrent / repeated refresh using the same confidential refresh token must also succeed.
	grant3, err := w.service.RefreshAccessToken(ctx, oauth.RefreshInput{
		ClientID: reg.ClientID, Secret: reg.ClientSecret, RefreshToken: grant1.RefreshToken, Resource: canonical,
	}, canonical)
	if err != nil || grant3.RefreshToken != grant1.RefreshToken || grant3.AccessToken == grant2.AccessToken {
		t.Fatalf("second confidential refresh: %+v %v", grant3, err)
	}
	if _, err := w.service.Authenticate(ctx, grant2.AccessToken); err != nil {
		t.Fatalf("grant2 access token rejected after concurrent refresh: %v", err)
	}
	if _, err := w.service.Authenticate(ctx, grant3.AccessToken); err != nil {
		t.Fatalf("grant3 access token rejected: %v", err)
	}

	// RFC 7009 revoke revokes the grant family immediately (both access tokens and refresh token).
	if err := w.service.RevokeToken(ctx, reg.ClientID, reg.ClientSecret, grant1.RefreshToken); err != nil {
		t.Fatalf("revoke confidential refresh token: %v", err)
	}
	if _, err := w.service.Authenticate(ctx, grant2.AccessToken); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("grant2 access token survived RFC 7009 revocation: %v", err)
	}
	if _, err := w.service.Authenticate(ctx, grant3.AccessToken); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("grant3 access token survived RFC 7009 revocation: %v", err)
	}
	if _, err := w.service.RefreshAccessToken(ctx, oauth.RefreshInput{
		ClientID: reg.ClientID, Secret: reg.ClientSecret, RefreshToken: grant1.RefreshToken, Resource: canonical,
	}, canonical); !errors.Is(err, oauth.ErrInvalidGrant) {
		t.Fatalf("revoked confidential refresh token still worked: %v", err)
	}

	// Part B: Public clients (token_endpoint_auth_method=none) strictly rotate refresh tokens
	// and revoke the whole grant family on refresh token replay.
	pub, err := w.service.RegisterDynamicClient(ctx, oauth.RegisterInput{
		ClientName:              "Public CLI",
		RedirectURIs:            []string{"http://127.0.0.1/callback"},
		TokenEndpointAuthMethod: oauth.AuthMethodNone,
	})
	if err != nil {
		t.Fatalf("register public DCR: %v", err)
	}
	pubQ := oauth.AuthorizeQuery{
		ResponseType: "code", ClientID: pub.ClientID, RedirectURI: "http://127.0.0.1:51111/callback",
		CodeChallenge: pkcePair(verifier), CodeChallengeMethod: "S256", Scope: "mcp.read", Resource: canonical,
	}
	pubRedir, err := w.service.CreateAuthorizationCode(ctx, w.owner, false, oauth.AuthorizeDecision{
		Query: pubQ, Approve: true, AgentID: &w.agent, Scopes: []string{oauth.ScopeRead},
	}, canonical)
	if err != nil {
		t.Fatalf("authorize public: %v", err)
	}
	pubParsed, _ := url.Parse(pubRedir)
	pub1, err := w.service.ExchangeAuthorizationCode(ctx, oauth.CodeExchangeInput{
		ClientID: pub.ClientID, Code: pubParsed.Query().Get("code"),
		RedirectURI: pubQ.RedirectURI, CodeVerifier: verifier, Resource: canonical,
	}, canonical)
	if err != nil {
		t.Fatalf("exchange public: %v", err)
	}
	pub2, err := w.service.RefreshAccessToken(ctx, oauth.RefreshInput{
		ClientID: pub.ClientID, RefreshToken: pub1.RefreshToken, Resource: canonical,
	}, canonical)
	if err != nil || pub2.RefreshToken == pub1.RefreshToken {
		t.Fatalf("rotate public refresh: %+v %v", pub2, err)
	}
	// Replay pub1.RefreshToken -> revokes pub2 too!
	if _, err := w.service.RefreshAccessToken(ctx, oauth.RefreshInput{
		ClientID: pub.ClientID, RefreshToken: pub1.RefreshToken, Resource: canonical,
	}, canonical); !errors.Is(err, oauth.ErrInvalidGrant) {
		t.Fatalf("public refresh replay: %v", err)
	}
	if _, err := w.service.Authenticate(ctx, pub2.AccessToken); !errors.Is(err, oauth.ErrInvalidToken) {
		t.Fatalf("public access token survived refresh replay: %v", err)
	}
}
