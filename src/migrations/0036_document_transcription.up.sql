-- AIshie Core — migration 0036 (up)
-- Platform-managed PDF/text transcription configuration, job ledger, and
-- lease support for Core's built-in transcription worker.

BEGIN;

SET LOCAL lock_timeout = '10s';

-- Core's own transcription worker holds leases with claimed_by_credential_id NULL,
-- while external document_text service credentials continue to record theirs.
ALTER TABLE document_version_text
    DROP CONSTRAINT document_version_text_lease_held,
    ADD CONSTRAINT document_version_text_lease_held
        CHECK ((status = 'working') = (lease_id IS NOT NULL)
               AND (lease_id IS NULL) = (claimed_until IS NULL)
               AND (status <> 'working' OR claimed_at IS NOT NULL));

-- Singleton platform transcription configuration: one row when saved, with an
-- optimistic-concurrency version counter and an API key sealed with SECRETS_KEY.
CREATE TABLE document_transcription_settings (
    singleton            boolean          PRIMARY KEY DEFAULT true CHECK (singleton),
    enabled              boolean          NOT NULL DEFAULT false,
    provider             text,
    adapter              text,
    model                text,
    base_url             text,
    region               text,
    api_key_sealed       text,
    max_output_tokens    integer,
    temperature          double precision,
    reasoning_effort     text,
    concurrency          integer          NOT NULL DEFAULT 2,
    version              bigint           NOT NULL DEFAULT 1,
    updated_by_actor_id  uuid             REFERENCES actor (id) ON DELETE SET NULL,
    updated_at           timestamptz      NOT NULL DEFAULT now(),
    CONSTRAINT document_transcription_settings_provider_valid CHECK (
        provider IS NULL OR provider IN (
            'anthropic', 'openai', 'gemini', 'openrouter', 'deepseek', 'qwen', 'glm', 'bedrock'
        )
    ),
    CONSTRAINT document_transcription_settings_adapter_valid CHECK (
        adapter IS NULL OR adapter IN (
            'anthropic', 'openai_chat', 'openai_responses', 'gemini', 'bedrock_converse'
        )
    ),
    CONSTRAINT document_transcription_settings_model_valid CHECK (
        model IS NULL OR (btrim(model) <> '' AND char_length(model) <= 200)
    ),
    CONSTRAINT document_transcription_settings_base_url_valid CHECK (
        base_url IS NULL OR (base_url ~ '^https?://[^\s]+$' AND char_length(base_url) <= 500)
    ),
    CONSTRAINT document_transcription_settings_region_valid CHECK (
        region IS NULL OR (btrim(region) <> '' AND char_length(region) <= 64)
    ),
    CONSTRAINT document_transcription_settings_api_key_sealed_valid CHECK (
        api_key_sealed IS NULL OR api_key_sealed ~ '^v[0-9]+\.[0-9a-f]{16}\.[A-Za-z0-9_-]{39,}$'
    ),
    CONSTRAINT document_transcription_settings_max_tokens_valid CHECK (
        max_output_tokens IS NULL OR max_output_tokens BETWEEN 256 AND 65536
    ),
    CONSTRAINT document_transcription_settings_temperature_valid CHECK (
        temperature IS NULL OR (temperature >= 0 AND temperature <= 2)
    ),
    CONSTRAINT document_transcription_settings_reasoning_valid CHECK (
        reasoning_effort IS NULL OR reasoning_effort IN ('minimal', 'low', 'medium', 'high')
    ),
    CONSTRAINT document_transcription_settings_concurrency_valid CHECK (concurrency BETWEEN 1 AND 8),
    CONSTRAINT document_transcription_settings_version_valid CHECK (version >= 1),
    CONSTRAINT document_transcription_settings_model_whole CHECK (
        (provider IS NULL) = (adapter IS NULL)
        AND (provider IS NULL) = (model IS NULL)
        AND (region IS NULL OR provider = 'bedrock')
    ),
    CONSTRAINT document_transcription_settings_complete CHECK (
        NOT enabled
        OR (provider IS NOT NULL
            AND adapter IS NOT NULL
            AND model IS NOT NULL
            AND api_key_sealed IS NOT NULL
            AND ((provider = 'bedrock') = (region IS NOT NULL)))
    )
);

-- Operational history of built-in document transcription runs for platform admins.
CREATE TABLE document_transcription_job (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    version_id        uuid        NOT NULL,
    file_id           uuid        NOT NULL,
    course_id         uuid        NOT NULL REFERENCES course (id),
    document_id       uuid        NOT NULL,
    filename          text        NOT NULL,
    media_type        text        NOT NULL,
    byte_size         bigint      NOT NULL,
    state             text        NOT NULL,
    attempts          integer     NOT NULL,
    provider          text,
    model             text,
    pages             integer,
    chunks            integer,
    input_tokens      bigint      NOT NULL DEFAULT 0,
    output_tokens     bigint      NOT NULL DEFAULT 0,
    reasoning_tokens  bigint      NOT NULL DEFAULT 0,
    error_code        text,
    error_message     text,
    started_at        timestamptz NOT NULL,
    heartbeat_at      timestamptz NOT NULL,
    finished_at       timestamptz,
    FOREIGN KEY (document_id, course_id) REFERENCES document (id, course_id),
    FOREIGN KEY (version_id, document_id) REFERENCES document_version (id, document_id),
    FOREIGN KEY (file_id, version_id) REFERENCES document_version_file (id, version_id) ON DELETE CASCADE,
    CONSTRAINT document_transcription_job_filename_valid CHECK (
        btrim(filename) <> '' AND char_length(filename) <= 255
    ),
    CONSTRAINT document_transcription_job_media_type_valid CHECK (
        btrim(media_type) <> '' AND char_length(media_type) <= 255
    ),
    CONSTRAINT document_transcription_job_byte_size_valid CHECK (byte_size >= 0),
    CONSTRAINT document_transcription_job_state_valid CHECK (
        state IN ('running', 'succeeded', 'failed', 'skipped')
    ),
    CONSTRAINT document_transcription_job_attempts_valid CHECK (attempts >= 1),
    CONSTRAINT document_transcription_job_pages_valid CHECK (pages IS NULL OR pages >= 1),
    CONSTRAINT document_transcription_job_chunks_valid CHECK (chunks IS NULL OR chunks >= 0),
    CONSTRAINT document_transcription_job_tokens_valid CHECK (
        input_tokens >= 0 AND output_tokens >= 0 AND reasoning_tokens >= 0
    ),
    CONSTRAINT document_transcription_job_error_required CHECK (
        (state IN ('failed', 'skipped')) = (error_code IS NOT NULL)
        AND (error_code IS NULL OR char_length(error_code) BETWEEN 1 AND 64)
    ),
    CONSTRAINT document_transcription_job_error_message_valid CHECK (
        error_message IS NULL OR (state IN ('failed', 'skipped') AND char_length(error_message) BETWEEN 1 AND 500)
    ),
    CONSTRAINT document_transcription_job_finished_matches_state CHECK (
        (state = 'running') = (finished_at IS NULL)
    )
);

CREATE INDEX document_transcription_job_started_idx
    ON document_transcription_job (started_at DESC, id DESC);
CREATE INDEX document_transcription_job_state_started_idx
    ON document_transcription_job (state, started_at DESC);

COMMIT;
