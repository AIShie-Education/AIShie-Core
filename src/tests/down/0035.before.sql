-- AIshie Core — before 0035_mcp_oauth21.down.sql, in make db-test-sql
-- Prove that down removes dynamic clients, authorization codes and refresh tokens,
-- while pre-bound confidential clients and their agents stay in 0034 shape.
\set ON_ERROR_STOP 1
\set QUIET 1
BEGIN;
INSERT INTO actor (id, kind, display_name)
VALUES ('00000000-0000-0000-0035-0000000000b1', 'human', 'OAuth owner');
INSERT INTO actor (id, kind, display_name, owner_actor_id, hosting)
VALUES ('00000000-0000-0000-0035-0000000000a1', 'agent', 'OAuth agent',
        '00000000-0000-0000-0035-0000000000b1', 'mcp');
INSERT INTO oauth_client (id, agent_actor_id, label, secret_hash, scopes, redirect_uris, grant_types, token_endpoint_auth_method, dynamic)
VALUES
    ('00000000-0000-0000-0035-0000000000c1', NULL, 'Dynamic client', NULL,
     ARRAY['mcp.read'], ARRAY['http://127.0.0.1/callback'],
     ARRAY['authorization_code', 'refresh_token'], 'none', true),
    ('00000000-0000-0000-0035-0000000000c2', '00000000-0000-0000-0035-0000000000a1',
     'Bound confidential client', 'sha256:' || repeat('1', 64),
     ARRAY['mcp.read'], ARRAY['https://vertexaisearch.cloud.google.com/oauth-redirect'],
     ARRAY['authorization_code', 'refresh_token'], 'client_secret_basic', false);
INSERT INTO oauth_authorization_code (id, client_id, agent_actor_id, authorized_by_actor_id, code_hash, redirect_uri, scopes, code_challenge, created_at, expires_at)
VALUES ('00000000-0000-0000-0035-000000000e01', '00000000-0000-0000-0035-0000000000c1',
        '00000000-0000-0000-0035-0000000000a1', '00000000-0000-0000-0035-0000000000b1',
        'sha256:' || repeat('a', 64), 'http://127.0.0.1/callback', ARRAY['mcp.read'],
        repeat('b', 43), now(), now() + interval '5 minutes');
INSERT INTO oauth_refresh_token (id, grant_id, client_id, agent_actor_id, authorized_by_actor_id, token_hash, scopes, created_at, expires_at)
VALUES ('00000000-0000-0000-0035-000000000f01', '00000000-0000-0000-0035-000000000e01',
        '00000000-0000-0000-0035-0000000000c2', '00000000-0000-0000-0035-0000000000a1',
        '00000000-0000-0000-0035-0000000000b1', 'sha256:' || repeat('c', 64), ARRAY['mcp.read'],
        now(), now() + interval '30 days');
COMMIT;
