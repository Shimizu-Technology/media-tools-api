-- Require a fresh token for each job claim. The extra triggers on audio
-- transcription fields, checkpoints and evidence also reject old SQL during
-- a running attempt and its retry delay. Drain every job type before upgrade.
-- Older writers of other media and enrichment fields lack these checks.

ALTER TABLE background_jobs
    ADD COLUMN IF NOT EXISTS lease_token UUID,
    ADD COLUMN IF NOT EXISTS revoked_lease_token UUID;

-- Track overlapping pre-dispatch reservation attempts on durable usage rows.
-- A charge is released only if it was not already settled by a prior/unknown
-- dispatch and every overlapping attempt explicitly refused before dispatch.
ALTER TABLE account_transcription_usage
    ADD COLUMN IF NOT EXISTS pending_attempt_tokens UUID[] NOT NULL DEFAULT '{}',
    ADD COLUMN IF NOT EXISTS dispatch_settled BOOLEAN NOT NULL DEFAULT TRUE;

ALTER TABLE account_ai_request_reservations
    ADD COLUMN IF NOT EXISTS pending_attempt_tokens UUID[] NOT NULL DEFAULT '{}',
    ADD COLUMN IF NOT EXISTS dispatch_settled BOOLEAN NOT NULL DEFAULT TRUE;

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

    -- An exact, revoked claim can undo an undispatched reservation, never
    -- dispatch or write results. A replacement must not inherit this right.
    IF NEW.status = 'running' THEN
        NEW.revoked_lease_token := NULL;
    ELSIF OLD.status = 'running' AND NEW.status = 'failed' AND ctrl IN ('cancel', 'delete') THEN
        NEW.revoked_lease_token := OLD.lease_token;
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
        -- Summary refusal cleanup may restore pending_usage on the same owner
        -- only while no replacement has claimed the row.
        IF ctrl = 'usage_refund'
           AND NEW.status = 'running'
           AND NEW.locked_by IS NOT DISTINCT FROM OLD.locked_by
           AND NEW.lease_expires_at IS NOT DISTINCT FROM OLD.lease_expires_at THEN
            RETURN NEW;
        END IF;

        IF is_reclaim THEN
            IF NEW.lease_token IS NULL OR NEW.lease_token IS NOT DISTINCT FROM OLD.lease_token THEN
                NEW.lease_token := gen_random_uuid();
            END IF;
            RETURN NEW;
        END IF;

        RAISE EXCEPTION 'background job lease expired or superseded'
            USING ERRCODE = '40001';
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
            USING ERRCODE = '40001';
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
    IF ctrl IN ('cancel', 'delete', 'retry', 'expire_exhausted') THEN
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
      AND (status = 'running' OR (status = 'queued' AND started_at IS NOT NULL))
    LIMIT 1;

    IF FOUND THEN
        IF active_token IS NULL OR presented_token <> active_token::text
           OR active_expires_at IS NULL OR active_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'audio transcription write rejected: stale or missing lease token'
                USING ERRCODE = '40001';
        END IF;
        RETURN NEW;
    END IF;

    -- No running audio_transcription job exists. Reject unguarded legacy worker
    -- mutations against terminal states (e.g., after user cancellation or completion).
    IF OLD.status IN ('completed', 'failed') THEN
        IF NEW.status = 'processing' THEN
            RAISE EXCEPTION 'audio transcription cannot transition directly from terminal status to processing'
                USING ERRCODE = '40001';
        END IF;
        IF OLD.status = 'failed' AND NEW.status = 'completed' THEN
            RAISE EXCEPTION 'audio transcription cannot complete from failed status'
                USING ERRCODE = '40001';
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
                USING ERRCODE = '40001';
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
      AND (status = 'running' OR (status = 'queued' AND started_at IS NOT NULL))
    LIMIT 1;

    IF FOUND THEN
        IF active_token IS NULL OR presented_token <> active_token::text
           OR active_expires_at IS NULL OR active_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'audio checkpoint write rejected: stale or missing lease token'
                USING ERRCODE = '40001';
        END IF;
        RETURN NEW;
    END IF;

    SELECT status INTO audio_status FROM audio_transcriptions WHERE id = NEW.audio_id;
    IF audio_status IS NULL OR audio_status NOT IN ('pending', 'processing') THEN
        RAISE EXCEPTION 'audio checkpoint write rejected: audio transcription is not active'
            USING ERRCODE = '40001';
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
    IF target_type <> 'audio' OR ctrl = 'delete' THEN
        RETURN COALESCE(NEW, OLD);
    END IF;

    SELECT lease_token, lease_expires_at
    INTO active_token, active_expires_at
    FROM background_jobs
    WHERE job_type = 'audio_transcription'
      AND resource_id = target_id
      AND (status = 'running' OR (status = 'queued' AND started_at IS NOT NULL))
    LIMIT 1;

    IF FOUND THEN
        IF active_token IS NULL OR presented_token <> active_token::text
           OR active_expires_at IS NULL OR active_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'media segment write rejected: stale or missing lease token'
                USING ERRCODE = '40001';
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
