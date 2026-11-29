-- Agent-actor OAuth 2.1 (migrations 0034 and 0035). Lists deliberately select
-- no secret, authorization code, or token hash; those are needed only by authentication.

-- name: InsertOAuthClient :exec
INSERT INTO oauth_client (
    id, agent_actor_id, label, secret_hash, scopes, redirect_uris,
    grant_types, token_endpoint_auth_method, dynamic, created_by_actor_id, created_at
)
VALUES (
    sqlc.arg(id), sqlc.narg(agent_actor_id), sqlc.arg(label), sqlc.narg(secret_hash), sqlc.arg(scopes),
    sqlc.arg(redirect_uris), sqlc.arg(grant_types), sqlc.arg(token_endpoint_auth_method), sqlc.arg(dynamic),
    sqlc.narg(created_by_actor_id), sqlc.arg(created_at)
);

-- name: ListOAuthClientsForAgent :many
SELECT id, agent_actor_id, label, scopes, redirect_uris, grant_types, token_endpoint_auth_method, dynamic,
       created_by_actor_id, created_at, rotated_at, revoked_at
FROM oauth_client
WHERE agent_actor_id = sqlc.arg(agent_actor_id)
ORDER BY created_at DESC, id;

-- name: GetOAuthClientForAgent :one
SELECT id, agent_actor_id, label, scopes, redirect_uris, grant_types, token_endpoint_auth_method, dynamic,
       created_by_actor_id, created_at, rotated_at, revoked_at
FROM oauth_client
WHERE id = sqlc.arg(id) AND agent_actor_id = sqlc.arg(agent_actor_id);

-- name: GetOAuthClientByID :one
SELECT c.id, c.agent_actor_id, c.label, c.scopes, c.redirect_uris, c.grant_types,
       c.token_endpoint_auth_method, c.dynamic, c.revoked_at,
       a.display_name AS agent_display_name, a.kind AS agent_kind, a.status AS agent_status,
       coalesce(a.hosting, '')::text AS agent_hosting, a.owner_actor_id AS agent_owner_actor_id,
       o.status AS agent_owner_status
FROM oauth_client c
LEFT JOIN actor a ON a.id = c.agent_actor_id
LEFT JOIN actor o ON o.id = a.owner_actor_id
WHERE c.id = sqlc.arg(id);

-- name: LockOAuthClientForToken :one
-- Secret verification, token issue, rotation and revocation serialize on the
-- client row, so a rotation cannot leave a newly issued token valid under the
-- old secret. Agent kind and standing are checked on every token request.
SELECT c.id, c.agent_actor_id, c.label, c.secret_hash, c.scopes, c.redirect_uris,
       c.grant_types, c.token_endpoint_auth_method, c.dynamic, c.created_by_actor_id,
       c.created_at, c.rotated_at, c.revoked_at,
       coalesce(a.kind, '')::text AS agent_kind, coalesce(a.status, '')::text AS agent_status,
       a.owner_actor_id AS agent_owner_actor_id, o.status AS agent_owner_status
FROM oauth_client c
LEFT JOIN actor a ON a.id = c.agent_actor_id
LEFT JOIN actor o ON o.id = a.owner_actor_id
WHERE c.id = sqlc.arg(id)
FOR UPDATE OF c;

-- name: RotateOAuthClientSecret :execrows
UPDATE oauth_client SET secret_hash = sqlc.arg(secret_hash), rotated_at = sqlc.arg(rotated_at)
WHERE id = sqlc.arg(id) AND agent_actor_id = sqlc.arg(agent_actor_id)
  AND revoked_at IS NULL AND token_endpoint_auth_method <> 'none';

-- name: RevokeOAuthClient :execrows
UPDATE oauth_client SET revoked_at = sqlc.arg(revoked_at)
WHERE id = sqlc.arg(id) AND agent_actor_id = sqlc.arg(agent_actor_id) AND revoked_at IS NULL;

-- name: RevokeOAuthAccessTokensForClient :exec
UPDATE oauth_access_token SET revoked_at = sqlc.arg(revoked_at)
WHERE client_id = sqlc.arg(client_id) AND revoked_at IS NULL;

-- name: RevokeOAuthAuthorizationCodesForClient :exec
UPDATE oauth_authorization_code SET revoked_at = sqlc.arg(revoked_at)
WHERE client_id = sqlc.arg(client_id) AND revoked_at IS NULL AND used_at IS NULL;

-- name: RevokeOAuthRefreshTokensForClient :exec
UPDATE oauth_refresh_token SET revoked_at = sqlc.arg(revoked_at)
WHERE client_id = sqlc.arg(client_id) AND revoked_at IS NULL;

-- name: InsertOAuthAccessToken :exec
INSERT INTO oauth_access_token (id, client_id, agent_actor_id, grant_id, token_hash, scopes, resource, created_at, expires_at)
VALUES (sqlc.arg(id), sqlc.arg(client_id), sqlc.arg(agent_actor_id), sqlc.narg(grant_id),
        sqlc.arg(token_hash), sqlc.arg(scopes), sqlc.arg(resource), sqlc.arg(created_at), sqlc.arg(expires_at));

-- name: GetOAuthAccessTokenByHash :one
-- Every MCP request checks the token, its client and its agent again. Rotation
-- and revocation mark every outstanding token revoked in the same transaction.
SELECT t.id, t.client_id, t.agent_actor_id, t.scopes, t.resource, t.created_at, t.expires_at,
       t.revoked_at, t.last_used_at, c.revoked_at AS client_revoked_at,
       a.kind AS agent_kind, a.status AS agent_status,
       a.owner_actor_id AS agent_owner_actor_id, o.status AS agent_owner_status
FROM oauth_access_token t
JOIN oauth_client c ON c.id = t.client_id
JOIN actor a ON a.id = t.agent_actor_id
LEFT JOIN actor o ON o.id = a.owner_actor_id
WHERE t.token_hash = sqlc.arg(token_hash);

-- name: RevokeOAuthAccessTokenByHash :exec
UPDATE oauth_access_token SET revoked_at = sqlc.arg(revoked_at)
WHERE token_hash = sqlc.arg(token_hash) AND client_id = sqlc.arg(client_id) AND revoked_at IS NULL;

-- name: TouchOAuthAccessToken :exec
-- Best-effort usage accounting, at most one write a minute per token.
UPDATE oauth_access_token SET last_used_at = sqlc.arg(last_used_at)
WHERE id = sqlc.arg(id)
  AND (last_used_at IS NULL OR last_used_at < sqlc.arg(last_used_at)::timestamptz - interval '1 minute');

-- name: ListActiveMCPAgentsForOwner :many
SELECT a.id, a.display_name,
       (SELECT count(*) FROM course_member m
         WHERE m.actor_id = a.id AND m.status = 'active'
           AND (m.expires_at IS NULL OR m.expires_at > sqlc.arg(now))) AS seats
FROM actor a
WHERE a.kind = 'agent' AND (a.hosting = 'mcp' OR a.hosting IS NULL)
  AND a.status = 'active' AND a.owner_actor_id = sqlc.arg(owner_actor_id)
ORDER BY a.created_at DESC, a.id;

-- name: GetMCPAgentForAuthorize :one
SELECT a.id, a.display_name, coalesce(a.hosting, '')::text AS hosting, a.status,
       a.owner_actor_id, o.status AS owner_status,
       (SELECT count(*) FROM course_member m
         WHERE m.actor_id = a.id AND m.status = 'active'
           AND (m.expires_at IS NULL OR m.expires_at > sqlc.arg(now))) AS seats
FROM actor a
LEFT JOIN actor o ON o.id = a.owner_actor_id
WHERE a.id = sqlc.arg(id) AND a.kind = 'agent';

-- name: InsertOAuthAuthorizationCode :exec
INSERT INTO oauth_authorization_code (
    id, client_id, agent_actor_id, authorized_by_actor_id, code_hash, redirect_uri,
    scopes, resource, code_challenge, code_challenge_method, created_at, expires_at
)
VALUES (
    sqlc.arg(id), sqlc.arg(client_id), sqlc.arg(agent_actor_id), sqlc.arg(authorized_by_actor_id),
    sqlc.arg(code_hash), sqlc.arg(redirect_uri), sqlc.arg(scopes), sqlc.arg(resource),
    sqlc.arg(code_challenge), sqlc.arg(code_challenge_method), sqlc.arg(created_at), sqlc.arg(expires_at)
);

-- name: LockOAuthAuthorizationCodeByHash :one
SELECT code.id, code.client_id, code.agent_actor_id, code.authorized_by_actor_id,
       code.redirect_uri, code.scopes, code.resource, code.code_challenge, code.code_challenge_method,
       code.created_at, code.expires_at, code.used_at, code.revoked_at,
       cl.secret_hash AS client_secret_hash, cl.token_endpoint_auth_method AS client_auth_method,
       cl.grant_types AS client_grant_types, cl.revoked_at AS client_revoked_at,
       a.kind AS agent_kind, a.status AS agent_status,
       a.owner_actor_id AS agent_owner_actor_id, o.status AS agent_owner_status
FROM oauth_authorization_code code
JOIN oauth_client cl ON cl.id = code.client_id
JOIN actor a ON a.id = code.agent_actor_id
LEFT JOIN actor o ON o.id = a.owner_actor_id
WHERE code.code_hash = sqlc.arg(code_hash)
FOR UPDATE OF code, cl;

-- name: MarkOAuthAuthorizationCodeUsed :exec
UPDATE oauth_authorization_code SET used_at = sqlc.arg(used_at)
WHERE id = sqlc.arg(id);

-- name: InsertOAuthRefreshToken :exec
INSERT INTO oauth_refresh_token (
    id, grant_id, client_id, agent_actor_id, authorized_by_actor_id, token_hash,
    scopes, resource, created_at, expires_at
)
VALUES (
    sqlc.arg(id), sqlc.arg(grant_id), sqlc.arg(client_id), sqlc.arg(agent_actor_id),
    sqlc.narg(authorized_by_actor_id), sqlc.arg(token_hash), sqlc.arg(scopes),
    sqlc.arg(resource), sqlc.arg(created_at), sqlc.arg(expires_at)
);

-- name: LockOAuthRefreshTokenByHash :one
SELECT t.id, t.grant_id, t.client_id, t.agent_actor_id, t.authorized_by_actor_id,
       t.scopes, t.resource, t.created_at, t.expires_at, t.rotated_at, t.revoked_at,
       cl.secret_hash AS client_secret_hash, cl.token_endpoint_auth_method AS client_auth_method,
       cl.grant_types AS client_grant_types, cl.revoked_at AS client_revoked_at,
       a.kind AS agent_kind, a.status AS agent_status,
       a.owner_actor_id AS agent_owner_actor_id, o.status AS agent_owner_status
FROM oauth_refresh_token t
JOIN oauth_client cl ON cl.id = t.client_id
JOIN actor a ON a.id = t.agent_actor_id
LEFT JOIN actor o ON o.id = a.owner_actor_id
WHERE t.token_hash = sqlc.arg(token_hash)
FOR UPDATE OF t, cl;

-- name: MarkOAuthRefreshTokenRotated :exec
UPDATE oauth_refresh_token SET rotated_at = sqlc.arg(rotated_at)
WHERE id = sqlc.arg(id);

-- name: RevokeOAuthGrantRefreshTokens :exec
UPDATE oauth_refresh_token SET revoked_at = sqlc.arg(revoked_at)
WHERE grant_id = sqlc.arg(grant_id) AND revoked_at IS NULL;

-- name: RevokeOAuthGrantAccessTokens :exec
UPDATE oauth_access_token SET revoked_at = sqlc.arg(revoked_at)
WHERE grant_id = sqlc.arg(grant_id) AND revoked_at IS NULL;

-- name: RevokeOAuthGrantRefreshTokensForAgent :execrows
UPDATE oauth_refresh_token SET revoked_at = sqlc.arg(revoked_at)
WHERE grant_id = sqlc.arg(grant_id) AND agent_actor_id = sqlc.arg(agent_actor_id) AND revoked_at IS NULL;

-- name: RevokeOAuthGrantAccessTokensForAgent :execrows
UPDATE oauth_access_token SET revoked_at = sqlc.arg(revoked_at)
WHERE grant_id = sqlc.arg(grant_id) AND agent_actor_id = sqlc.arg(agent_actor_id) AND revoked_at IS NULL;

-- name: ListOAuthGrantsForAgent :many
WITH first_rt AS (
    SELECT DISTINCT ON (t.grant_id)
           t.grant_id, t.created_at
    FROM oauth_refresh_token t
    WHERE t.agent_actor_id = sqlc.arg(agent_actor_id)
    ORDER BY t.grant_id, t.created_at ASC, t.id ASC
),
latest_rt AS (
    SELECT DISTINCT ON (t.grant_id)
           t.grant_id, t.client_id, t.scopes, t.expires_at, t.revoked_at
    FROM oauth_refresh_token t
    WHERE t.agent_actor_id = sqlc.arg(agent_actor_id)
    ORDER BY t.grant_id, t.created_at DESC, t.id DESC
)
SELECT l.grant_id, l.client_id, cl.label AS client_label, cl.dynamic AS client_dynamic,
       l.scopes, f.created_at, l.expires_at, l.revoked_at, cl.revoked_at AS client_revoked_at
FROM latest_rt l
JOIN first_rt f ON f.grant_id = l.grant_id
JOIN oauth_client cl ON cl.id = l.client_id
ORDER BY f.created_at DESC, l.grant_id;
