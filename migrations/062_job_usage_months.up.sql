-- Keep billing metadata separate from replaceable queue payloads. NULL
-- identifies legacy jobs that may already have made a paid dispatch.
-- Setting the default separately avoids rewriting any historical job.
ALTER TABLE background_jobs ADD COLUMN usage_months JSONB;
ALTER TABLE background_jobs ALTER COLUMN usage_months SET DEFAULT '{}'::jsonb;

-- The ALTER lock closes the race after application preflight. A worker
-- from 061 may already have spent a previous month's quota. Even deferred
-- retries with reset attempts keep started_at. Drain them before upgrading.
DO $$
BEGIN
 IF EXISTS (
  SELECT FROM background_jobs
  WHERE job_type IN ('audio_transcription','transcript_extraction')
    AND (status='running' OR (status='queued' AND started_at IS NOT NULL))
 ) THEN
  RAISE EXCEPTION 'drain started speech jobs before migration 062';
 END IF;
END;
$$;

CREATE OR REPLACE FUNCTION reserve_media_admission() RETURNS TRIGGER AS $$
DECLARE account UUID; reserved BIGINT; admitted DATE;
BEGIN
 account:=NEW.user_id;
 IF account IS NULL AND NEW.api_key_id IS NOT NULL THEN SELECT user_id INTO account FROM api_keys WHERE id=NEW.api_key_id; END IF;
 IF account IS NULL THEN RETURN NEW; END IF;
 IF (TG_OP='INSERT' AND NEW.status IN ('pending','processing')) OR (TG_OP='UPDATE' AND NEW.status='pending' AND OLD.status='failed') THEN
  -- A retry must not swap an already charged duration for a smaller provisional
  -- one, because the provider was already paid for that attempt.
  IF NOT EXISTS (SELECT 1 FROM account_transcription_usage u WHERE u.user_id=account AND u.resource_id=NEW.id AND NOT u.provisional) THEN
   PERFORM reserve_transcription_usage(account,NEW.id,60,TRUE);
  END IF;
 ELSIF TG_OP='UPDATE' AND NEW.status='failed' AND OLD.status<>NEW.status THEN
  PERFORM 1 FROM account_usage_policies WHERE user_id=account FOR UPDATE;
  -- Admission never creates a hold alongside a paid charge. Such rows
  -- predate this job and must not be refunded by a failed re-transcription.
  IF EXISTS (SELECT FROM account_transcription_usage
             WHERE user_id=account AND resource_id=NEW.id AND NOT provisional) THEN
   RETURN NEW;
  END IF;
  -- Queue insertion and admission share transaction time. Only release
  -- this run's hold, never every historical month of the recording.
  SELECT date_trunc('month',created_at AT TIME ZONE 'UTC')::date INTO admitted
  FROM background_jobs
  WHERE resource_id=NEW.id AND job_type=CASE WHEN TG_TABLE_NAME='transcripts'
      THEN 'transcript_extraction' ELSE 'audio_transcription' END
  ORDER BY created_at DESC LIMIT 1;
  admitted:=COALESCE(admitted,date_trunc('month',NEW.created_at AT TIME ZONE 'UTC')::date);
  SELECT seconds INTO reserved FROM account_transcription_usage
  WHERE user_id=account AND resource_id=NEW.id AND provisional AND seconds>0
    AND month=admitted
  FOR UPDATE;
  IF FOUND THEN
   UPDATE account_transcription_usage SET seconds=0
   WHERE user_id=account AND resource_id=NEW.id AND month=admitted;
   UPDATE account_monthly_usage SET transcription_seconds=transcription_seconds-reserved
   WHERE user_id=account AND month=admitted;
  END IF;
 END IF;
 RETURN NEW;
END;
$$ LANGUAGE plpgsql;
