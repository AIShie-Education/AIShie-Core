-- AIshie Core — migration 0037 (up)
-- Cost accounting (pico-dollars) and unpriced-chunk tracking on built-in
-- document transcription jobs.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE document_transcription_job
    ADD COLUMN cost_pusd bigint NOT NULL DEFAULT 0
        CONSTRAINT document_transcription_job_cost_valid CHECK (cost_pusd >= 0),
    ADD COLUMN unpriced_chunks integer NOT NULL DEFAULT 0
        CONSTRAINT document_transcription_job_unpriced_valid CHECK (unpriced_chunks >= 0);

COMMIT;
