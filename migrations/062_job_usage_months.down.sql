-- Drain workers before reverting. Dropping the markers loses the original
-- months of refunded jobs. Never roll back with recoverable jobs in flight.
ALTER TABLE background_jobs DROP COLUMN usage_months;

CREATE OR REPLACE FUNCTION reserve_media_admission() RETURNS TRIGGER AS $$
DECLARE account UUID; reserved BIGINT;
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
  WITH released AS (
   UPDATE account_transcription_usage SET seconds=0
   WHERE user_id=account AND resource_id=NEW.id AND provisional
   RETURNING month
  ), refunds AS (
   SELECT u.month,sum(u.seconds) AS seconds FROM account_transcription_usage u
   WHERE u.user_id=account AND u.resource_id=NEW.id AND u.provisional GROUP BY u.month
  )
  UPDATE account_monthly_usage m SET transcription_seconds=GREATEST(0,m.transcription_seconds-r.seconds)
  FROM refunds r WHERE m.user_id=account AND m.month=r.month AND EXISTS(SELECT 1 FROM released);

 END IF;
 RETURN NEW;
END;
$$ LANGUAGE plpgsql;
