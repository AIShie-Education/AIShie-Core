-- AIshie Core — migration 0035 (down)
-- Reverts 0035_mcp_oauth21.up.sql back to 0034_mcp_oauth.up.sql.
--
-- Lost: every authorization code, refresh token, and dynamic or secret-less
-- public OAuth client (plus any tokens attached to them via ON DELETE CASCADE).
-- Pre-registered confidential clients and all actor rows remain.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TABLE IF EXISTS oauth_refresh_token;
DROP TABLE IF EXISTS oauth_authorization_code;

DROP INDEX IF EXISTS oauth_access_token_grant_idx;
ALTER TABLE oauth_access_token DROP COLUMN IF EXISTS grant_id;

DELETE FROM oauth_client WHERE agent_actor_id IS NULL OR secret_hash IS NULL OR dynamic;

ALTER TABLE oauth_client
    DROP CONSTRAINT IF EXISTS oauth_client_credentials_secret_valid,
    DROP CONSTRAINT IF EXISTS oauth_client_binding_valid,
    DROP CONSTRAINT IF EXISTS oauth_client_redirect_uris_valid,
    DROP CONSTRAINT IF EXISTS oauth_client_grant_types_valid,
    DROP CONSTRAINT IF EXISTS oauth_client_secret_hashed,
    DROP CONSTRAINT IF EXISTS oauth_client_auth_method_valid,
    DROP COLUMN IF EXISTS dynamic,
    DROP COLUMN IF EXISTS token_endpoint_auth_method,
    DROP COLUMN IF EXISTS grant_types,
    DROP COLUMN IF EXISTS redirect_uris,
    ALTER COLUMN secret_hash SET NOT NULL,
    ALTER COLUMN agent_actor_id SET NOT NULL,
    ADD CONSTRAINT oauth_client_secret_hashed CHECK (left(secret_hash, 7) = 'sha256:' AND char_length(secret_hash) = 71);

COMMIT;
