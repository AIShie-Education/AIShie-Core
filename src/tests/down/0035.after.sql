-- AIshie Core — after 0035_mcp_oauth21.down.sql, in make db-test-sql
\set ON_ERROR_STOP 1
\set QUIET 1
DO $chk$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = 'public'
               AND table_name IN ('oauth_authorization_code', 'oauth_refresh_token')) THEN
        RAISE EXCEPTION 'FAIL  0035 down: an OAuth 2.1 table remains';
    END IF;
    IF EXISTS (SELECT 1 FROM oauth_client WHERE id = '00000000-0000-0000-0035-0000000000c1') THEN
        RAISE EXCEPTION 'FAIL  0035 down: a dynamic public client remained';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM oauth_client WHERE id = '00000000-0000-0000-0035-0000000000c2') THEN
        RAISE EXCEPTION 'FAIL  0035 down: the bound confidential client was lost';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM actor WHERE id = '00000000-0000-0000-0035-0000000000a1') THEN
        RAISE EXCEPTION 'FAIL  0035 down: the agent actor was removed';
    END IF;
END $chk$;
DELETE FROM oauth_client WHERE id = '00000000-0000-0000-0035-0000000000c2';
DELETE FROM actor WHERE id IN ('00000000-0000-0000-0035-0000000000a1', '00000000-0000-0000-0035-0000000000b1');
\echo 'PASS  0035 down removes OAuth 2.1 additions cleanly and preserves 0034 schema'
