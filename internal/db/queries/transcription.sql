-- Built-in document transcription settings, jobs, and service credential checks.

-- name: GetDocumentTranscriptionSettings :one
SELECT singleton, enabled, provider, adapter, model, base_url, region, api_key_sealed,
       max_output_tokens, temperature, reasoning_effort, concurrency, version,
       updated_by_actor_id, updated_at
FROM document_transcription_settings
WHERE singleton = TRUE;

-- name: InsertDocumentTranscriptionSettings :one
INSERT INTO document_transcription_settings (
    singleton, enabled, provider, adapter, model, base_url, region, api_key_sealed,
    max_output_tokens, temperature, reasoning_effort, concurrency, version,
    updated_by_actor_id, updated_at
) VALUES (
    TRUE, sqlc.arg(enabled), sqlc.narg(provider), sqlc.narg(adapter), sqlc.narg(model),
    sqlc.narg(base_url), sqlc.narg(region), sqlc.narg(api_key_sealed),
    sqlc.narg(max_output_tokens), sqlc.narg(temperature), sqlc.narg(reasoning_effort),
    sqlc.arg(concurrency), 2, sqlc.narg(updated_by_actor_id), sqlc.arg(updated_at)
)
RETURNING singleton, enabled, provider, adapter, model, base_url, region, api_key_sealed,
          max_output_tokens, temperature, reasoning_effort, concurrency, version,
          updated_by_actor_id, updated_at;

-- name: UpdateDocumentTranscriptionSettings :one
UPDATE document_transcription_settings
SET enabled = sqlc.arg(enabled),
    provider = sqlc.narg(provider),
    adapter = sqlc.narg(adapter),
    model = sqlc.narg(model),
    base_url = sqlc.narg(base_url),
    region = sqlc.narg(region),
    api_key_sealed = sqlc.narg(api_key_sealed),
    max_output_tokens = sqlc.narg(max_output_tokens),
    temperature = sqlc.narg(temperature),
    reasoning_effort = sqlc.narg(reasoning_effort),
    concurrency = sqlc.arg(concurrency),
    version = version + 1,
    updated_by_actor_id = sqlc.narg(updated_by_actor_id),
    updated_at = sqlc.arg(updated_at)
WHERE singleton = TRUE AND version = sqlc.arg(expected_version)
RETURNING singleton, enabled, provider, adapter, model, base_url, region, api_key_sealed,
          max_output_tokens, temperature, reasoning_effort, concurrency, version,
          updated_by_actor_id, updated_at;

-- name: RewrapDocumentTranscriptionSecret :execrows
UPDATE document_transcription_settings
SET api_key_sealed = $1
WHERE singleton = TRUE AND api_key_sealed IS NOT NULL;

-- name: HasActiveServiceCredential :one
SELECT EXISTS (
    SELECT 1
    FROM credential c
    JOIN actor a ON a.id = c.actor_id
    WHERE c.kind = 'service'
      AND a.kind = 'service'
      AND a.status = 'active'
      AND a.service_scope = sqlc.arg(service)
      AND c.revoked_at IS NULL
      AND (c.expires_at IS NULL OR c.expires_at > sqlc.arg(now))
)::bool;

-- name: InsertDocumentTranscriptionJob :one
INSERT INTO document_transcription_job (
    version_id, file_id, course_id, document_id, filename, media_type, byte_size,
    state, attempts, provider, model, started_at, heartbeat_at
) VALUES (
    sqlc.arg(version_id), sqlc.arg(file_id), sqlc.arg(course_id), sqlc.arg(document_id),
    sqlc.arg(filename), sqlc.arg(media_type), sqlc.arg(byte_size),
    'running', sqlc.arg(attempts), sqlc.narg(provider), sqlc.narg(model),
    sqlc.arg(now), sqlc.arg(now)
)
RETURNING id;

-- name: TouchDocumentTranscriptionJob :exec
UPDATE document_transcription_job
SET heartbeat_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state = 'running';

-- name: FinishDocumentTranscriptionJob :exec
UPDATE document_transcription_job
SET state = sqlc.arg(state),
    pages = sqlc.narg(pages),
    chunks = sqlc.narg(chunks),
    input_tokens = sqlc.arg(input_tokens),
    output_tokens = sqlc.arg(output_tokens),
    reasoning_tokens = sqlc.arg(reasoning_tokens),
    cost_pusd = sqlc.arg(cost_pusd),
    unpriced_chunks = sqlc.arg(unpriced_chunks),
    error_code = sqlc.narg(error_code),
    error_message = sqlc.narg(error_message),
    heartbeat_at = sqlc.arg(now),
    finished_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state = 'running';

-- name: DropStaleDocumentTranscriptionJobs :execrows
UPDATE document_transcription_job
SET state = 'failed',
    error_code = 'interrupted',
    error_message = 'worker stopped before completion',
    finished_at = sqlc.arg(now)
WHERE state = 'running' AND heartbeat_at < sqlc.arg(stale_before);

-- name: DeleteOldDocumentTranscriptionJobs :execrows
DELETE FROM document_transcription_job
WHERE finished_at IS NOT NULL AND finished_at < $1;

-- name: CountDocumentTranscriptionSummary :one
SELECT
    (SELECT count(*)::bigint
     FROM document_version_text t
     JOIN document d ON d.id = t.document_id
     JOIN course c ON c.id = t.course_id
     WHERE t.status = 'pending' AND d.status = 'active' AND c.status <> 'archived') AS pending,
    count(*) FILTER (WHERE j.state = 'running')::bigint AS running,
    count(*) FILTER (WHERE j.state = 'succeeded' AND j.started_at >= sqlc.arg(since))::bigint AS succeeded_24h,
    count(*) FILTER (WHERE j.state = 'failed' AND j.started_at >= sqlc.arg(since))::bigint AS failed_24h,
    count(*) FILTER (WHERE j.state = 'skipped' AND j.started_at >= sqlc.arg(since))::bigint AS skipped_24h,
    COALESCE(sum(j.cost_pusd) FILTER (WHERE j.started_at >= sqlc.arg(since)), 0)::bigint AS cost_24h_pusd,
    count(*) FILTER (WHERE j.unpriced_chunks > 0 AND j.started_at >= sqlc.arg(since))::bigint AS unpriced_24h
FROM document_transcription_job j;

-- name: ListDocumentTranscriptionJobs :many
SELECT j.id, j.version_id, j.file_id, j.course_id, c.code AS course_code, c.section AS course_section,
       c.title AS course_title, j.document_id, d.title AS document_title,
       j.filename, j.media_type, j.byte_size, j.state, j.attempts, j.provider, j.model,
       j.pages, j.chunks, j.input_tokens, j.output_tokens, j.reasoning_tokens,
       j.cost_pusd, j.unpriced_chunks,
       j.error_code, j.error_message, j.started_at, j.heartbeat_at, j.finished_at
FROM document_transcription_job j
JOIN course c ON c.id = j.course_id
JOIN document d ON d.id = j.document_id
WHERE (sqlc.narg(state)::text IS NULL OR j.state = sqlc.narg(state))
  AND (sqlc.narg(before_started_at)::timestamptz IS NULL
       OR (j.started_at, j.id) < (sqlc.narg(before_started_at)::timestamptz, sqlc.narg(before_id)::uuid))
ORDER BY j.started_at DESC, j.id DESC
LIMIT sqlc.arg(max_rows);
