-- Require a fresh token for each job claim. The extra triggers on audio
-- transcription fields, checkpoints and evidence also reject old SQL during
-- any active job, including an unclaimed replacement after Stop. Drain every job type before upgrade.
-- Older writers of other media and enrichment fields lack these checks.

-- Several workers can finish a batch together. A status read may also
-- refresh the counters, but only one worker can claim the completion event.
ALTER TABLE batches ADD COLUMN IF NOT EXISTS completion_claimed BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE background_jobs
    ADD COLUMN IF NOT EXISTS lease_token UUID;

-- An old worker may have deferred unlinking a shared input, even if
-- its lease has expired. Recheck under the ALTER lock after preflight.
DO $$
BEGIN
    IF EXISTS (
        SELECT FROM background_jobs
        WHERE status = 'running' AND job_type = 'audio_transcription'
          AND COALESCE(payload->>'temp_file_path', '') <> ''
          AND COALESCE(payload->>'audio_s3_key', '') = ''
    ) THEN
        RAISE EXCEPTION 'drain local audio workers before migration 061';
    END IF;
END;
$$;

-- A pre-061 charge may have reached a provider. Give it one permanent
-- reference. New provisional durations start at one on first dispatch.
ALTER TABLE account_transcription_usage
    ADD COLUMN IF NOT EXISTS unrefused_attempts BIGINT NOT NULL DEFAULT 1 CHECK (unrefused_attempts > 0);
ALTER TABLE account_ai_request_reservations
    ADD COLUMN IF NOT EXISTS unrefused_attempts BIGINT NOT NULL DEFAULT 1 CHECK (unrefused_attempts > 0);

UPDATE background_jobs
SET lease_token = gen_random_uuid(), started_at = COALESCE(started_at, locked_at, updated_at)
WHERE status = 'running' AND lease_token IS NULL;

ALTER TABLE audio_transcriptions
    ADD COLUMN IF NOT EXISTS source_revision BIGINT NOT NULL DEFAULT 0;

CREATE OR REPLACE FUNCTION enforce_background_job_lease()
RETURNS TRIGGER AS $$
DECLARE
    ctrl TEXT := COALESCE(current_setting('app.job_control', true), '');
    presented_token TEXT := COALESCE(current_setting('app.job_lease_token', true), '');
    lease_expired BOOLEAN := FALSE;
    is_reclaim BOOLEAN := FALSE;
BEGIN
    -- Never let a pre-061 worker claim a local file. It would unlink
    -- the only copy on return, regardless of any later database refusal.
    IF NEW.status = 'running' AND NEW.job_type = 'audio_transcription'
       AND COALESCE(NEW.payload->>'temp_file_path', '') <> ''
       AND COALESCE(NEW.payload->>'audio_s3_key', '') = ''
       AND (TG_OP = 'INSERT' OR OLD.status <> 'running'
            OR NEW.attempts > OLD.attempts OR NEW.locked_by IS DISTINCT FROM OLD.locked_by)
       AND (NEW.lease_token IS NULL OR NEW.lease_token IS NOT DISTINCT FROM OLD.lease_token) THEN
        RAISE EXCEPTION 'local audio requires a fresh worker lease token'
            USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
    END IF;

    -- started_at survives requeue, even when the retry budget is reset.
    -- A queued retry has no authorized writer until its next live claim.
    IF NEW.status = 'running' THEN
        NEW.started_at := COALESCE(NEW.started_at, clock_timestamp());
    END IF;

    IF TG_OP = 'INSERT' THEN
        IF NEW.status = 'running' AND NEW.lease_token IS NULL THEN
            NEW.lease_token := gen_random_uuid();
        ELSIF NEW.status <> 'running' THEN
            NEW.lease_token := NULL;
        END IF;
        RETURN NEW;
    END IF;

    -- Leaving running always clears the active lease token.
    IF NEW.status <> 'running' THEN
        NEW.lease_token := NULL;
    END IF;

    -- Fresh claim from a non-running state always gets a unique lease token.
    IF OLD.status <> 'running' THEN
        IF NEW.status = 'running' AND NEW.lease_token IS NULL THEN
            NEW.lease_token := gen_random_uuid();
        END IF;
        RETURN NEW;
    END IF;

    -- Explicit control actions (user cancel, item delete, expired-exhausted sweep).
    IF ctrl IN ('cancel', 'delete', 'expire_exhausted') THEN
        RETURN NEW;
    END IF;

    lease_expired := OLD.lease_expires_at IS NOT NULL AND OLD.lease_expires_at <= clock_timestamp();
    is_reclaim := NEW.status = 'running'
        AND NEW.lease_expires_at IS NOT NULL
        AND NEW.lease_expires_at > clock_timestamp()
        AND (
            (NEW.lease_token IS NOT NULL AND NEW.lease_token IS DISTINCT FROM OLD.lease_token)
            OR (NEW.locked_by IS DISTINCT FROM OLD.locked_by AND NEW.attempts > OLD.attempts)
            OR (NEW.attempts > OLD.attempts AND NEW.locked_by IS NOT NULL)
        );

    IF lease_expired THEN
        -- A late refusal may update the summary accounting fields only.
        -- It cannot claim the job, extend the lease or change the status.
        IF ctrl = 'usage_refund'
           AND (to_jsonb(NEW) - 'payload' - 'updated_at') = (to_jsonb(OLD) - 'payload' - 'updated_at')
           AND (NEW.payload - 'pending_usage' - 'usage_dispatch') = (OLD.payload - 'pending_usage' - 'usage_dispatch') THEN
            RETURN NEW;
        END IF;

        IF is_reclaim THEN
            IF NEW.lease_token IS NULL OR NEW.lease_token IS NOT DISTINCT FROM OLD.lease_token THEN
                NEW.lease_token := gen_random_uuid();
            END IF;
            RETURN NEW;
        END IF;

        RAISE EXCEPTION 'background job lease expired or superseded'
            USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
    END IF;

    -- Live lease transferred to a new attempt/owner gets a fresh token.
    IF NEW.status = 'running'
       AND (NEW.locked_by IS DISTINCT FROM OLD.locked_by OR NEW.attempts > OLD.attempts) THEN
        IF NEW.lease_token IS NULL OR NEW.lease_token IS NOT DISTINCT FROM OLD.lease_token THEN
            NEW.lease_token := gen_random_uuid();
        END IF;
        RETURN NEW;
    END IF;

    -- If a caller presents a lease token, it must match the live row's token.
    IF OLD.lease_token IS NOT NULL
       AND presented_token <> ''
       AND presented_token <> OLD.lease_token::text THEN
        RAISE EXCEPTION 'background job lease token mismatch'
            USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS enforce_background_job_lease ON background_jobs;
CREATE TRIGGER enforce_background_job_lease
    BEFORE INSERT OR UPDATE ON background_jobs
    FOR EACH ROW
    EXECUTE FUNCTION enforce_background_job_lease();

CREATE OR REPLACE FUNCTION enforce_audio_processing_fence()
RETURNS TRIGGER AS $$
DECLARE
    ctrl TEXT := COALESCE(current_setting('app.job_control', true), '');
    presented_token TEXT := COALESCE(current_setting('app.job_lease_token', true), '');
    processing_changed BOOLEAN := FALSE;
    active_token UUID;
    active_expires_at TIMESTAMPTZ;
BEGIN
    IF ctrl IN ('cancel', 'delete', 'expire_exhausted') THEN
        RETURN NEW;
    END IF;

    processing_changed :=
        NEW.status IS DISTINCT FROM OLD.status
        OR NEW.processing_stage IS DISTINCT FROM OLD.processing_stage
        OR NEW.processing_progress IS DISTINCT FROM OLD.processing_progress
        OR NEW.retry_count IS DISTINCT FROM OLD.retry_count
        OR NEW.transcript_text IS DISTINCT FROM OLD.transcript_text
        OR NEW.word_count IS DISTINCT FROM OLD.word_count
        OR NEW.duration IS DISTINCT FROM OLD.duration
        OR NEW.language IS DISTINCT FROM OLD.language
        OR NEW.quality_warning IS DISTINCT FROM OLD.quality_warning
        OR NEW.omitted_ranges IS DISTINCT FROM OLD.omitted_ranges
        OR NEW.error_message IS DISTINCT FROM OLD.error_message;

    IF NOT processing_changed THEN
        RETURN NEW;
    END IF;

    SELECT lease_token, lease_expires_at
    INTO active_token, active_expires_at
    FROM background_jobs
    WHERE job_type = 'audio_transcription'
      AND resource_id = NEW.id
      AND status IN ('running', 'queued')
    LIMIT 1;

    IF FOUND THEN
        IF active_token IS NULL OR presented_token <> active_token::text
           OR active_expires_at IS NULL OR active_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'audio transcription write rejected: stale or missing lease token'
                USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
        END IF;
        RETURN NEW;
    END IF;

    -- No running audio_transcription job exists. Reject unguarded legacy worker
    -- mutations against terminal states (e.g., after user cancellation or completion).
    IF OLD.status IN ('completed', 'failed') THEN
        IF NEW.status = 'processing' THEN
            RAISE EXCEPTION 'audio transcription cannot transition directly from terminal status to processing'
                USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
        END IF;
        IF OLD.status = 'failed' AND NEW.status = 'completed' THEN
            RAISE EXCEPTION 'audio transcription cannot complete from failed status'
                USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
        END IF;
        IF NEW.status = OLD.status
           AND (
               NEW.retry_count IS DISTINCT FROM OLD.retry_count
               OR (
                   NEW.processing_progress IS DISTINCT FROM OLD.processing_progress
                   AND NOT (OLD.status = 'failed' AND NEW.processing_stage = 'invalid_source'
                            AND NEW.processing_progress = 100 AND OLD.processing_stage IS DISTINCT FROM 'invalid_source')
               )
               OR (
                   NEW.processing_stage IS DISTINCT FROM OLD.processing_stage
                   AND NOT (OLD.status = 'failed' AND NEW.processing_stage = 'invalid_source')
               )
           ) THEN
            RAISE EXCEPTION 'audio transcription progress write rejected on terminal status'
                USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
        END IF;
    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS enforce_audio_processing_fence ON audio_transcriptions;
CREATE TRIGGER enforce_audio_processing_fence
    BEFORE UPDATE ON audio_transcriptions
    FOR EACH ROW
    EXECUTE FUNCTION enforce_audio_processing_fence();

CREATE OR REPLACE FUNCTION enforce_audio_checkpoint_fence()
RETURNS TRIGGER AS $$
DECLARE
    presented_token TEXT := COALESCE(current_setting('app.job_lease_token', true), '');
    active_token UUID;
    active_expires_at TIMESTAMPTZ;
    audio_status TEXT;
BEGIN
    SELECT lease_token, lease_expires_at
    INTO active_token, active_expires_at
    FROM background_jobs
    WHERE job_type = 'audio_transcription'
      AND resource_id = NEW.audio_id
      AND status IN ('running', 'queued')
    LIMIT 1;

    IF FOUND THEN
        IF active_token IS NULL OR presented_token <> active_token::text
           OR active_expires_at IS NULL OR active_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'audio checkpoint write rejected: stale or missing lease token'
                USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
        END IF;
        RETURN NEW;
    END IF;

    SELECT status INTO audio_status FROM audio_transcriptions WHERE id = NEW.audio_id;
    IF audio_status IS NULL OR audio_status NOT IN ('pending', 'processing') THEN
        RAISE EXCEPTION 'audio checkpoint write rejected: audio transcription is not active'
            USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
    END IF;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS enforce_audio_checkpoint_fence ON audio_chunk_checkpoints;
CREATE TRIGGER enforce_audio_checkpoint_fence
    BEFORE INSERT OR UPDATE ON audio_chunk_checkpoints
    FOR EACH ROW
    EXECUTE FUNCTION enforce_audio_checkpoint_fence();

CREATE OR REPLACE FUNCTION enforce_media_segments_fence()
RETURNS TRIGGER AS $$
DECLARE
    target_type TEXT := COALESCE(NEW.item_type, OLD.item_type);
    target_id UUID := COALESCE(NEW.item_id, OLD.item_id);
    ctrl TEXT := COALESCE(current_setting('app.job_control', true), '');
    presented_token TEXT := COALESCE(current_setting('app.job_lease_token', true), '');
    active_token UUID;
    active_expires_at TIMESTAMPTZ;
BEGIN
    -- Parent deletion triggers from 036 also remove their evidence.
    -- A pre-061 summary has no locked parent and can resume even after
    -- all jobs and the parent itself have disappeared.
    IF TG_OP = 'DELETE' AND (ctrl = 'delete' OR pg_trigger_depth() > 1) THEN
        RETURN OLD;
    END IF;
    IF current_setting('app.segment_parent', true) IS DISTINCT FROM (target_type || ':' || target_id::text) THEN
        RAISE EXCEPTION 'media segment write requires a locked parent'
            USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
    END IF;
    IF target_type <> 'audio' THEN
        RETURN COALESCE(NEW, OLD);
    END IF;

    SELECT lease_token, lease_expires_at
    INTO active_token, active_expires_at
    FROM background_jobs
    WHERE job_type = 'audio_transcription'
      AND resource_id = target_id
      AND status IN ('running', 'queued')
    LIMIT 1;

    IF FOUND THEN
        IF active_token IS NULL OR presented_token <> active_token::text
           OR active_expires_at IS NULL OR active_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'media segment write rejected: stale or missing lease token'
                USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
        END IF;
    END IF;

    RETURN COALESCE(NEW, OLD);
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS enforce_media_segments_fence ON media_segments;
CREATE TRIGGER enforce_media_segments_fence
    BEFORE INSERT OR UPDATE OR DELETE ON media_segments
    FOR EACH ROW
    EXECUTE FUNCTION enforce_media_segments_fence();

-- The previous extractor writes by transcript ID even after it loses the
-- job. Only a live claim can publish or fail an extraction once it starts.
CREATE OR REPLACE FUNCTION enforce_transcript_processing_fence()
RETURNS TRIGGER AS $$
DECLARE
    presented TEXT := COALESCE(current_setting('app.job_lease_token', true), '');
BEGIN
    IF current_setting('app.job_control', true) = 'expire_exhausted' THEN
        RETURN NEW;
    END IF;
    IF OLD.status IN ('completed', 'failed') OR NOT EXISTS (
        SELECT FROM background_jobs
        WHERE job_type = 'transcript_extraction' AND resource_id = NEW.id
          AND status = 'running' AND lease_token::text = presented
          AND lease_expires_at > clock_timestamp()
    ) THEN
        RAISE EXCEPTION 'transcript write rejected: stale or missing lease token'
            USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS enforce_transcript_processing_fence ON transcripts;
CREATE TRIGGER enforce_transcript_processing_fence
    BEFORE UPDATE OF status, transcript_text, error_message ON transcripts
    FOR EACH ROW EXECUTE FUNCTION enforce_transcript_processing_fence();

-- A legacy extractor may ignore a rejected write and still try to notify.
-- It must create a delivery record before sending. Only the upgraded path
-- marks this insert, after winning a committed transition.
CREATE OR REPLACE FUNCTION enforce_processing_delivery_writer()
RETURNS TRIGGER AS $$
BEGIN
    IF current_setting('app.processing_delivery', true) IS DISTINCT FROM '061' THEN
        RAISE EXCEPTION 'delivery requires an upgraded processing worker'
            USING ERRCODE = '40001', CONSTRAINT = 'processing_lease_fence';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS enforce_processing_delivery_writer ON webhook_deliveries;
CREATE TRIGGER enforce_processing_delivery_writer
    BEFORE INSERT ON webhook_deliveries
    FOR EACH ROW WHEN (NEW.event IN ('transcript.failed', 'transcript.completed',
        'audio.failed', 'audio.completed', 'summary.failed', 'summary.completed', 'batch.completed'))
    EXECUTE FUNCTION enforce_processing_delivery_writer();
