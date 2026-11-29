-- AIshie Core — migration 0035 (up)
-- OAuth 2.1 for /mcp: Authorization Code + PKCE S256, Refresh Token rotation,
-- Dynamic Client Registration (RFC 7591), and pre-registered client redirect URIs.
--
-- Pre-existing OAuth 2.0 Client Credentials rows receive
-- grant_types = {'client_credentials'}, token_endpoint_auth_method = 'client_secret_basic',
-- redirect_uris = '{}', dynamic = false and remain valid unchanged.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE oauth_client
    ALTER COLUMN agent_actor_id DROP NOT NULL,
    ALTER COLUMN secret_hash DROP NOT NULL,
    ADD COLUMN redirect_uris              text[]  NOT NULL DEFAULT ARRAY[]::text[],
    ADD COLUMN grant_types                text[]  NOT NULL DEFAULT ARRAY['client_credentials']::text[],
    ADD COLUMN token_endpoint_auth_method text    NOT NULL DEFAULT 'client_secret_basic',
    ADD COLUMN dynamic                    boolean NOT NULL DEFAULT false,
    DROP CONSTRAINT oauth_client_secret_hashed,
    ADD CONSTRAINT oauth_client_auth_method_valid CHECK (
        token_endpoint_auth_method IN ('none', 'client_secret_basic', 'client_secret_post')
    ),
    ADD CONSTRAINT oauth_client_secret_hashed CHECK (
        (token_endpoint_auth_method = 'none' AND secret_hash IS NULL) OR
        (token_endpoint_auth_method IN ('client_secret_basic', 'client_secret_post')
            AND secret_hash IS NOT NULL AND left(secret_hash, 7) = 'sha256:' AND char_length(secret_hash) = 71)
    ),
    ADD CONSTRAINT oauth_client_grant_types_valid CHECK (
        cardinality(grant_types) > 0 AND grant_types <@ ARRAY['client_credentials', 'authorization_code', 'refresh_token']::text[]
    ),
    ADD CONSTRAINT oauth_client_redirect_uris_valid CHECK (
        cardinality(redirect_uris) <= 10 AND (NOT ('authorization_code' = ANY(grant_types)) OR cardinality(redirect_uris) > 0)
    ),
    ADD CONSTRAINT oauth_client_binding_valid CHECK (
        (NOT dynamic AND agent_actor_id IS NOT NULL) OR
        (dynamic AND agent_actor_id IS NULL AND NOT ('client_credentials' = ANY(grant_types)))
    ),
    ADD CONSTRAINT oauth_client_credentials_secret_valid CHECK (
        NOT ('client_credentials' = ANY(grant_types)) OR secret_hash IS NOT NULL
    );

ALTER TABLE oauth_access_token
    ADD COLUMN grant_id uuid;

CREATE INDEX oauth_access_token_grant_idx ON oauth_access_token (grant_id)
    WHERE grant_id IS NOT NULL AND revoked_at IS NULL;

CREATE TABLE oauth_authorization_code (
    id                    uuid        PRIMARY KEY,
    client_id             uuid        NOT NULL REFERENCES oauth_client (id) ON DELETE CASCADE,
    agent_actor_id        uuid        NOT NULL REFERENCES actor (id) ON DELETE CASCADE,
    authorized_by_actor_id uuid       NOT NULL REFERENCES actor (id) ON DELETE CASCADE,
    code_hash             text        NOT NULL UNIQUE,
    redirect_uri          text        NOT NULL,
    scopes                text[]      NOT NULL,
    resource              text        NOT NULL DEFAULT '/mcp',
    code_challenge        text        NOT NULL,
    code_challenge_method text        NOT NULL DEFAULT 'S256',
    created_at            timestamptz NOT NULL DEFAULT now(),
    expires_at            timestamptz NOT NULL,
    used_at               timestamptz,
    revoked_at            timestamptz,
    CONSTRAINT oauth_authorization_code_hashed CHECK (left(code_hash, 7) = 'sha256:' AND char_length(code_hash) = 71),
    CONSTRAINT oauth_authorization_code_redirect_valid CHECK (btrim(redirect_uri) <> '' AND char_length(redirect_uri) <= 512),
    CONSTRAINT oauth_authorization_code_scopes_valid CHECK (
        cardinality(scopes) > 0 AND scopes <@ ARRAY['mcp.read', 'mcp.write']::text[]
    ),
    CONSTRAINT oauth_authorization_code_resource_mcp CHECK (resource = '/mcp'),
    CONSTRAINT oauth_authorization_code_challenge_valid CHECK (char_length(code_challenge) BETWEEN 43 AND 128),
    CONSTRAINT oauth_authorization_code_method_s256 CHECK (code_challenge_method = 'S256'),
    CONSTRAINT oauth_authorization_code_lifetime_valid CHECK (
        expires_at > created_at AND expires_at <= created_at + interval '5 minutes'
    )
);

CREATE INDEX oauth_authorization_code_client_idx ON oauth_authorization_code (client_id);
CREATE INDEX oauth_authorization_code_agent_idx ON oauth_authorization_code (agent_actor_id, created_at DESC, id);
CREATE INDEX oauth_authorization_code_expiry_idx ON oauth_authorization_code (expires_at)
    WHERE used_at IS NULL AND revoked_at IS NULL;

CREATE TABLE oauth_refresh_token (
    id                     uuid        PRIMARY KEY,
    grant_id               uuid        NOT NULL,
    client_id              uuid        NOT NULL REFERENCES oauth_client (id) ON DELETE CASCADE,
    agent_actor_id         uuid        NOT NULL REFERENCES actor (id) ON DELETE CASCADE,
    authorized_by_actor_id uuid        REFERENCES actor (id) ON DELETE CASCADE,
    token_hash             text        NOT NULL UNIQUE,
    scopes                 text[]      NOT NULL,
    resource               text        NOT NULL DEFAULT '/mcp',
    created_at             timestamptz NOT NULL DEFAULT now(),
    expires_at             timestamptz NOT NULL,
    rotated_at             timestamptz,
    revoked_at             timestamptz,
    CONSTRAINT oauth_refresh_token_hashed CHECK (left(token_hash, 7) = 'sha256:' AND char_length(token_hash) = 71),
    CONSTRAINT oauth_refresh_token_scopes_valid CHECK (
        cardinality(scopes) > 0 AND scopes <@ ARRAY['mcp.read', 'mcp.write']::text[]
    ),
    CONSTRAINT oauth_refresh_token_resource_mcp CHECK (resource = '/mcp'),
    CONSTRAINT oauth_refresh_token_lifetime_valid CHECK (
        expires_at > created_at AND expires_at <= created_at + interval '30 days'
    )
);

CREATE INDEX oauth_refresh_token_grant_idx ON oauth_refresh_token (grant_id);
CREATE INDEX oauth_refresh_token_client_idx ON oauth_refresh_token (client_id) WHERE revoked_at IS NULL;
CREATE INDEX oauth_refresh_token_agent_idx ON oauth_refresh_token (agent_actor_id, created_at DESC, id);
CREATE INDEX oauth_refresh_token_expiry_idx ON oauth_refresh_token (expires_at)
    WHERE revoked_at IS NULL AND rotated_at IS NULL;

COMMIT;
