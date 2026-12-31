# Processing Attempt Lease Fencing

Issue: [#148](https://github.com/Shimizu-Technology/media-tools-api/issues/148) (`p1.07`)

## Overview

Media Tools enforces single-owner control for durable background processing attempts across lease expiry, process restart, repeated claims (including distinct claims from the same worker pool), user cancellation ("Stop processing"), item deletion, and mixed-version deployments.

## Mechanism

1. **Per-claim `lease_token` (`migrations/061_fence_processing_attempts.up.sql`)**:
   - Every claim of a `background_jobs` row generates a fresh UUID `lease_token` (even when `attempts` resets or the same worker pool reclaims an expired row).
   - Leaving `running` (`queued`, `completed`, `failed`) clears `lease_token = NULL`.
   - `audio_transcriptions.source_revision` increments monotonically on each committed publication.

2. **Application-level lease authentication (`internal/database/job_lease.go`, `background_jobs.go`, `summary_lease.go`, `usage_claim.go`)**:
   - Every heartbeat, release, requeue, terminal failure, start, progress update, chunk checkpoint write, summary/formatting/waveform write, and publication transaction locks the `background_jobs` row FIRST (`FOR UPDATE`, canonical lock order), verifies `id`, `job_type`, `resource_id`, `status = 'running'`, `locked_by`, `lease_token`, and database clock (`lease_expires_at > clock_timestamp()`), and sets transaction-local `app.job_lease_token`.
   - Heartbeat loss (`ErrJobLeaseLost`) immediately cancels the in-flight job's derived context so stalled work stops without additional provider I/O or notifications.
   - `CompleteAudioTranscriptionWithSegmentsWithLease`, `CompleteTranscriptWithSegmentsWithLease`, and `CompleteAudioWaveformWithLease` publish results, swap evidence, schedule derivative jobs, and mark `background_jobs` `completed` in a single atomic transaction.
   - Completion and failure webhooks fire only after commit by the caller that actually transitioned the row, preventing duplicate notifications.

3. **Database-level fencing triggers (mixed-version protection)**:
   - `enforce_background_job_lease` (`BEFORE INSERT OR UPDATE ON background_jobs`): rejects heartbeats, completions, failures, or requeues against expired leases (`lease_expires_at <= clock_timestamp()`), rejects token mismatches, and ensures every claim/reclaim gets a fresh `lease_token`.
   - `enforce_audio_processing_fence` (`BEFORE UPDATE ON audio_transcriptions`): rejects any transcription-field mutation while an active `audio_transcription` job has a `lease_token` unless the transaction presents the matching live `app.job_lease_token` (or an explicit control path `cancel`/`delete`/`retry`/`expire_exhausted`). Also rejects unguarded legacy worker transitions out of terminal `completed`/`failed` states.
   - `enforce_audio_checkpoint_fence` (`BEFORE INSERT OR UPDATE ON audio_chunk_checkpoints`): rejects unauthenticated or stale checkpoint writes.
   - `enforce_media_segments_fence` (`BEFORE INSERT OR UPDATE OR DELETE ON media_segments`): rejects unauthenticated or stale audio segment mutations while an active `audio_transcription` job is running.

4. **Cancellation & Deletion Precedence**:
   - `CancelAudioTranscriptionForActor` atomically revokes active `audio_transcription` `background_jobs` rows and marks the audio item `failed` while preserving accepted audio storage (`audio_s3_key`) and prior usable results (`transcript_text`, `summary_text`, `media_segments`, `transcript_chat_sessions`).
   - `DeleteAudioTranscriptionForActor`, `DeleteAudioTranscription`, `DeleteTranscriptForActor`, and `DeleteTranscript` atomically revoke all active `background_jobs` rows for the resource before deleting segments and the resource row.

## Safe Deployment & Rollback Boundaries

### Release Ordering
- **Hold order**: Release #174 (model retirement cutoffs & billing guards) first, then #176 (server timing diagnostics), then this change (#148).
- **Production frontend**: No frontend files changed; no Netlify production rebuild is expected.

### Forward Rollout (Mixed Deployment)
1. **Recommended**: Drain or pause older unfenced worker instances before applying migration `061` and starting the fenced binary.
2. **Mixed-version safety**: If an older unfenced binary is still finishing an in-flight job when migration `061` is applied and a newer fenced binary reclaims the expired job (or the user cancels/deletes the item), PostgreSQL triggers reject the older binary's unguarded SQL (`ERRCODE 40001`), rolling back its writes and preventing duplicate publication, checkpoint corruption, or derivative scheduling.

### Rollback Boundaries
- **Rollback floor**: Never roll back below the #174 cutoff-guarded release.
- **Rolling back the Go binary while keeping migration `061` active**: Older unfenced binaries do not present `app.job_lease_token`, so their audio processing mutations will be rejected by the database triggers until either the fenced binary is restored or migration `061` is rolled back.
- **Rolling back migration `061` (`migrations/061_fence_processing_attempts.down.sql`)**:
  1. Drain active workers so no in-flight worker assumes database-enforced lease-token fencing.
  2. Apply `061_fence_processing_attempts.down.sql`, which drops the four fencing triggers/functions and removes `background_jobs.lease_token` and `audio_transcriptions.source_revision` without data loss to transcripts, audio, or usage tables.
  3. Deploy the prior (#176) binary.
