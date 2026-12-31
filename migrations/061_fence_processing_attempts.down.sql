-- Rollback for 061_fence_processing_attempts.
-- Drain active workers before rolling back this migration so no in-flight
-- worker assumes database-enforced lease token fencing.

DROP TRIGGER IF EXISTS enforce_processing_delivery_writer ON webhook_deliveries;
DROP FUNCTION IF EXISTS enforce_processing_delivery_writer();

DROP TRIGGER IF EXISTS enforce_transcript_processing_fence ON transcripts;
DROP FUNCTION IF EXISTS enforce_transcript_processing_fence();

DROP TRIGGER IF EXISTS enforce_media_segments_fence ON media_segments;
DROP FUNCTION IF EXISTS enforce_media_segments_fence();

DROP TRIGGER IF EXISTS enforce_audio_checkpoint_fence ON audio_chunk_checkpoints;
DROP FUNCTION IF EXISTS enforce_audio_checkpoint_fence();

DROP TRIGGER IF EXISTS enforce_audio_processing_fence ON audio_transcriptions;
DROP FUNCTION IF EXISTS enforce_audio_processing_fence();

DROP TRIGGER IF EXISTS enforce_background_job_lease ON background_jobs;
DROP FUNCTION IF EXISTS enforce_background_job_lease();

ALTER TABLE audio_transcriptions
    DROP COLUMN IF EXISTS source_revision;

ALTER TABLE account_ai_request_reservations
    DROP COLUMN IF EXISTS unrefused_attempts;

ALTER TABLE account_transcription_usage
    DROP COLUMN IF EXISTS unrefused_attempts;

ALTER TABLE background_jobs
    DROP COLUMN IF EXISTS lease_token;

ALTER TABLE batches DROP COLUMN IF EXISTS completion_claimed;
