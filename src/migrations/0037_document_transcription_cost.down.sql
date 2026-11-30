-- AIshie Core — migration 0037 (down)

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE document_transcription_job
    DROP COLUMN unpriced_chunks,
    DROP COLUMN cost_pusd;

COMMIT;
