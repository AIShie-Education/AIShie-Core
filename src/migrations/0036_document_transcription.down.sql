-- AIshie Core — migration 0036 (down)

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TABLE document_transcription_job;
DROP TABLE document_transcription_settings;

-- Return built-in worker leases (which held no service credential) to pending
-- before restoring the stricter lease constraint.
UPDATE document_version_text
SET status = 'pending',
    lease_id = NULL,
    claimed_until = NULL,
    claimed_at = NULL
WHERE status = 'working' AND claimed_by_credential_id IS NULL;

ALTER TABLE document_version_text
    DROP CONSTRAINT document_version_text_lease_held,
    ADD CONSTRAINT document_version_text_lease_held
        CHECK ((status = 'working') = (lease_id IS NOT NULL)
               AND (lease_id IS NULL) = (claimed_until IS NULL)
               AND (status <> 'working' OR (claimed_by_credential_id IS NOT NULL AND claimed_at IS NOT NULL)));

COMMIT;
