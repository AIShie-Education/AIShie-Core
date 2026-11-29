-- AIshie Core — after 0035_mcp_oauth21.up.sql, in make db-test-sql
\set ON_ERROR_STOP 1
\set QUIET 1

DO $chk$
DECLARE missing text;
BEGIN
    SELECT string_agg(t, ', ') INTO missing
    FROM unnest(ARRAY['oauth_authorization_code', 'oauth_refresh_token']) AS t
    WHERE NOT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = 'public' AND table_name = t);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'FAIL  0035 up: no table %', missing;
    END IF;
    SELECT string_agg(i, ', ') INTO missing
    FROM unnest(ARRAY['oauth_access_token_grant_idx',
                      'oauth_authorization_code_client_idx', 'oauth_authorization_code_agent_idx', 'oauth_authorization_code_expiry_idx',
                      'oauth_refresh_token_grant_idx', 'oauth_refresh_token_client_idx', 'oauth_refresh_token_agent_idx', 'oauth_refresh_token_expiry_idx']) AS i
    WHERE NOT EXISTS (SELECT 1 FROM pg_class c JOIN pg_index x ON x.indexrelid = c.oid
                      WHERE c.relname = i AND x.indisvalid);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'FAIL  0035 up: no valid index %', missing;
    END IF;
END $chk$;

BEGIN;
INSERT INTO actor (id, kind, display_name)
VALUES ('00000000-0000-0000-0035-0000000000b1', 'human', 'OAuth owner');
INSERT INTO actor (id, kind, display_name, owner_actor_id, hosting)
VALUES ('00000000-0000-0000-0035-0000000000a1', 'agent', 'OAuth 2.1 agent',
        '00000000-0000-0000-0035-0000000000b1', 'mcp');
INSERT INTO oauth_client (id, agent_actor_id, label, secret_hash, scopes, redirect_uris, grant_types, token_endpoint_auth_method, dynamic)
VALUES
    ('00000000-0000-0000-0035-0000000000c1', NULL, 'Dynamic public client', NULL,
     ARRAY['mcp.read', 'mcp.write'], ARRAY['http://127.0.0.1/callback'],
     ARRAY['authorization_code', 'refresh_token'], 'none', true),
    ('00000000-0000-0000-0035-0000000000c2', '00000000-0000-0000-0035-0000000000a1',
     'Pre-registered OAuth 2.1 client', 'sha256:' || repeat('1', 64),
     ARRAY['mcp.read'], ARRAY['https://vertexaisearch.cloud.google.com/oauth-redirect'],
     ARRAY['authorization_code', 'refresh_token'], 'client_secret_post', false);

INSERT INTO oauth_authorization_code (id, client_id, agent_actor_id, authorized_by_actor_id, code_hash, redirect_uri, scopes, code_challenge, created_at, expires_at)
VALUES ('00000000-0000-0000-0035-000000000e01', '00000000-0000-0000-0035-0000000000c1',
        '00000000-0000-0000-0035-0000000000a1', '00000000-0000-0000-0035-0000000000b1',
        'sha256:' || repeat('a', 64), 'http://127.0.0.1:4321/callback', ARRAY['mcp.read'],
        repeat('b', 43), now(), now() + interval '5 minutes');

INSERT INTO oauth_refresh_token (id, grant_id, client_id, agent_actor_id, authorized_by_actor_id, token_hash, scopes, created_at, expires_at)
VALUES ('00000000-0000-0000-0035-000000000f01', '00000000-0000-0000-0035-000000000e01',
        '00000000-0000-0000-0035-0000000000c1', '00000000-0000-0000-0035-0000000000a1',
        '00000000-0000-0000-0035-0000000000b1', 'sha256:' || repeat('c', 64), ARRAY['mcp.read'],
        now(), now() + interval '30 days');

DO $chk$
BEGIN
    BEGIN
        INSERT INTO oauth_client (id, agent_actor_id, label, secret_hash, redirect_uris, grant_types, token_endpoint_auth_method, dynamic)
        VALUES ('00000000-0000-0000-0035-0000000000c3', NULL, 'Dynamic client credentials', 'sha256:' || repeat('9', 64),
                ARRAY['https://app.example/cb'], ARRAY['client_credentials'], 'client_secret_basic', true);
        RAISE EXCEPTION 'FAIL  0035 up: dynamic client allowed client_credentials without an agent';
    EXCEPTION WHEN check_violation THEN
    END;
    BEGIN
        INSERT INTO oauth_client (id, agent_actor_id, label, secret_hash, redirect_uris, grant_types, token_endpoint_auth_method, dynamic)
        VALUES ('00000000-0000-0000-0035-0000000000c4', '00000000-0000-0000-0035-0000000000a1',
                'No redirect', 'sha256:' || repeat('9', 64), ARRAY[]::text[], ARRAY['authorization_code'], 'client_secret_basic', false);
        RAISE EXCEPTION 'FAIL  0035 up: authorization_code client allowed with empty redirect_uris';
    EXCEPTION WHEN check_violation THEN
    END;
    BEGIN
        INSERT INTO oauth_authorization_code (id, client_id, agent_actor_id, authorized_by_actor_id, code_hash, redirect_uri, scopes, code_challenge, created_at, expires_at)
        VALUES ('00000000-0000-0000-0035-000000000e02', '00000000-0000-0000-0035-0000000000c1',
                '00000000-0000-0000-0035-0000000000a1', '00000000-0000-0000-0035-0000000000b1',
                'sha256:' || repeat('d', 64), 'http://127.0.0.1/cb', ARRAY['mcp.read'],
                repeat('b', 43), now(), now() + interval '6 minutes');
        RAISE EXCEPTION 'FAIL  0035 up: auth code longer than five minutes was accepted';
    EXCEPTION WHEN check_violation THEN
    END;
    BEGIN
        INSERT INTO oauth_authorization_code (id, client_id, agent_actor_id, authorized_by_actor_id, code_hash, redirect_uri, scopes, code_challenge, code_challenge_method, created_at, expires_at)
        VALUES ('00000000-0000-0000-0035-000000000e03', '00000000-0000-0000-0035-0000000000c1',
                '00000000-0000-0000-0035-0000000000a1', '00000000-0000-0000-0035-0000000000b1',
                'sha256:' || repeat('e', 64), 'http://127.0.0.1/cb', ARRAY['mcp.read'],
                repeat('b', 43), 'plain', now(), now() + interval '5 minutes');
        RAISE EXCEPTION 'FAIL  0035 up: non-S256 PKCE method was accepted';
    EXCEPTION WHEN check_violation THEN
    END;
    BEGIN
        INSERT INTO oauth_refresh_token (id, grant_id, client_id, agent_actor_id, authorized_by_actor_id, token_hash, scopes, created_at, expires_at)
        VALUES ('00000000-0000-0000-0035-000000000f02', '00000000-0000-0000-0035-000000000e01',
                '00000000-0000-0000-0035-0000000000c1', '00000000-0000-0000-0035-0000000000a1',
                '00000000-0000-0000-0035-0000000000b1', 'sha256:' || repeat('f', 64), ARRAY['mcp.read'],
                now(), now() + interval '31 days');
        RAISE EXCEPTION 'FAIL  0035 up: refresh token longer than 30 days was accepted';
    EXCEPTION WHEN check_violation THEN
    END;
END $chk$;
ROLLBACK;
\echo 'PASS  0035 up enforces OAuth 2.1 client bindings, PKCE S256, code and refresh lifetimes'
