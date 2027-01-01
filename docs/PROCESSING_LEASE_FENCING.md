# Processing Attempt Lease Fencing

Issue: [#148](https://github.com/Shimizu-Technology/media-tools-api/issues/148) (`p1.07`)

## Overview

Media Tools enforces single-owner control for durable background processing attempts across lease expiry, process restart, repeated claims (including distinct claims from the same worker pool), user cancellation ("Stop processing"), and item deletion. Older binaries cannot safely share active work with this release. The extra database checks for legacy writers cover audio transcription fields, checkpoints, evidence writes for all three media types and transcript extraction. The delivery journal rejects attempts by pre-061 workers to queue processing notifications. Other media and enrichment depend on draining all workers before migration.

## Mechanism

1. **Per-claim `lease_token` (`migrations/061_fence_processing_attempts.up.sql`)**:
   - Every claim of a `background_jobs` row generates a fresh UUID `lease_token` (even when `attempts` resets or the same worker pool reclaims an expired row).
   - `started_at` records the first claim. It survives requeue even when attempts reset. All queued jobs lack a publisher. Stop followed by Retry can create a new row with an empty `started_at`. The fence rejects progress, checkpoint, evidence and publication writes until a worker claims the row.
   - Leaving `running` (`queued`, `completed`, `failed`) clears `lease_token = NULL`.
   - `audio_transcriptions.source_revision` increments monotonically on each committed publication.

2. **Application-level lease authentication (`internal/database/job_lease.go`, `background_jobs.go`, `summary_lease.go`, `usage_claim.go`)**:
   - A worker updating a resource locks the job first, checks its identity, owner, token and expiry against the database clock, then sets the transaction-local `app.job_lease_token`. Single-statement lease changes check ownership and expiry in their update predicate.
   - Heartbeat loss (`ErrJobLeaseLost`) cancels the in-flight request context. A request already sent may still be billed. A heartbeat that observes a completed job cannot cancel the remaining batch bookkeeping or failure notification.
   - `CompleteAudioTranscriptionWithSegmentsWithLease`, `CompleteTranscriptWithSegmentsWithLease`, and `CompleteAudioWaveformWithLease` publish results, swap evidence, schedule derivative jobs, and mark `background_jobs` `completed` in a single atomic transaction.
   - Each attempt downloads and transcodes in its own temporary directory. Losing a lease preserves any shared local input. A successful publication wakes consumers of jobs already queued in the transaction.
   - Completion and failure webhooks follow a committed transition. Failed jobs capture the failure and recipient scope inside that transaction. Delivery uses that snapshot after commit, so a retry cannot substitute its own result or error. The delivery journal locks the source row when admitting the event. If deletion commits first, no delivery record is created. A rollback leaves the original event eligible. The service checks the source and active subscription again before each HTTP attempt, including after retry backoff. No database locks span network I/O. Deletion cannot recall a request that has already passed the final check or erase existing delivery history.
   - For a batch, a worker locks the batch, recounts after acquiring the lock, then claims the completion event with `batches.completion_claimed`. Concurrent status reads can refresh counts without consuming this claim. This prevents duplicate scheduling. A crash between the claim and webhook enqueue can still lose a notification.
   - Summary workers check their claim before filling missing evidence. All legacy evidence writers lock the parent, compare the current text and insert only if the item still has no evidence. A late summary cannot repopulate a deleted item or replace timestamps.
   - Failure locks the claim and keeps it active until after all resource and refund writes. The final update checks the database clock again. Startup recovery skips a visible active job before trying to insert, so a closing job cannot block recovery on its unique index while waiting for the parent.
   - Backfill dispatchers check their claim when starting, when scheduling each child and when completing the run. Run completion and job completion share one commit.

3. **Database-level fencing triggers (mixed-version protection)**:
   - `enforce_background_job_lease` (`BEFORE INSERT OR UPDATE ON background_jobs`): rejects heartbeats, completions, failures, or requeues against expired leases (`lease_expires_at <= clock_timestamp()`), rejects token mismatches, and ensures every claim/reclaim gets a fresh `lease_token`.
   - `enforce_transcript_processing_fence` checks the live extraction token for changes to transcript status, text or error details. An older extractor cannot overwrite a result after reclaim. The expiry sweep can still fail exhausted jobs.
   - `enforce_processing_delivery_writer` requires a transaction-local version marker on the delivery insert. An old extractor ignores some failed database writes and tries to send a failure webhook anyway. Its delivery insert fails before any outbound request. The marker distinguishes binary versions. The sending worker still has to win the terminal transition.
   - `enforce_audio_processing_fence` (`BEFORE UPDATE ON audio_transcriptions`): rejects any transcription-field mutation while an `audio_transcription` job is queued or running unless the transaction presents the matching live `app.job_lease_token` (or an explicit control path `cancel`/`delete`/`expire_exhausted`). Also rejects unguarded legacy worker transitions out of terminal `completed`/`failed` states.
   - `enforce_audio_checkpoint_fence` (`BEFORE INSERT OR UPDATE ON audio_chunk_checkpoints`): rejects unauthenticated or stale checkpoint writes.
   - `enforce_media_segments_fence` (`BEFORE INSERT OR UPDATE OR DELETE ON media_segments`): requires the transaction to mark the specific parent it has locked or created. A legacy summary cannot replace existing evidence or recreate it after deletion. Parent deletion still cascades. An active audio transcription also requires the current lease.

4. **Cancellation & Deletion Precedence**:
   - `CancelAudioTranscriptionForActor` atomically revokes active `audio_transcription` `background_jobs` rows and marks the audio item `failed` while preserving accepted audio storage (`audio_s3_key`) and prior usable results (`transcript_text`, `summary_text`, `media_segments`, `transcript_chat_sessions`).
   - Stop and Delete lock the parent before reading the job list, so they see work committed while waiting for that lock. Transcript publication uses the same sequence to retire earlier formatting and summary jobs before creating new ones. If a worker holds a target job, the transaction releases the parent and retries for a bounded time. This prevents a lock cycle. If Stop or Delete cannot confirm success, the API responds with HTTP 503 and a Retry-After header. The job may still be running.
   - `DeleteAudioTranscriptionForActor`, `DeleteAudioTranscription`, `DeleteTranscriptForActor`, and `DeleteTranscript` atomically revoke all active `background_jobs` rows for the resource before deleting segments and the resource row.
   - Account deletion locks API keys and challenges, includes queued account mail, and refreshes the summary IDs after locking transcripts. A final sweep catches jobs committed during the purge. If a worker holds a late job lock, the sweep uses `NOWAIT`. On lock contention or a deadlock the server rolls back before retrying, up to seven times within the request deadline.
   - Handlers wake workers after the transaction commits. They never resubmit the job. Startup recovery checks the current parent state under a shared lock before inserting a missing job and leaves existing payloads intact.
   - For uploads without object storage, Stop, lease replacement, provider refusal and save failure keep the shared recording available for retry. The temporary file can disappear on a host restart or storage cleanup. Keep the original. Successful publication or a permanently invalid source permits removal only under the retry lock after checking the job and its generation. A newer retry wins even if it has already stopped or finished. Explicit retry verifies the stored upload path on the same host and attaches it to the new job before commit. A missing or untrusted file rolls back admission. The S3 route still queues with one statement. Item and account deletion capture the stored filename and job path before the transaction ends. Only after commit does the server remove a matching regular file in its own temporary directory. A rollback leaves the bytes intact. A crash after commit or a filesystem failure can still leave a file for operator cleanup.

## Safe Deployment & Rollback Boundaries

### Usage during recovery

Each reservation adds one reference to the charge. The model policy runs its reservation and final refusal callback at most once per attempt, even across parallel chunks. Refusal removes one reference under the account lock for transcription and automatic AI work, or the job lock for a manual summary. Counts use constant space. The last refusal releases the charge. For a manual summary it restores the pending slot while work is active, or returns it to the original month if failure or deletion already won.

The worker checks the live claim on each provider request, including a later chunk, fallback or retry. It rechecks model eligibility after the lease query. A request that may have reached a provider keeps its reference. This includes a crash between reservation and dispatch. Pre-upgrade charges start with one reference so a later refusal cannot refund them. A refusal can update accounting after a claim changes hands, but grants no permission to publish or send a new request.

### Release Ordering
- **Hold order**: Release #174 (model retirement cutoffs & billing guards) first, then #176 (server timing diagnostics), then #179 (partial transcript warnings), then this change (#148).
- **Production frontend**: No frontend files changed; no Netlify production rebuild is expected.

### Forward rollout

Migration 061 requires a maintenance window and separate production schema approval. Even an unexpired older worker cannot supply the new token. Its checkpoint or publication can fail after the provider has already billed the request. Do not use a rolling deployment with active work.

1. Record the current #179-or-later build, database version 60, all instances and any separate consumers. Confirm there is no active upload or unfinished work. Pause public admission, verify both API paths are blocked and drain the queue, including deferred jobs. Verify again before merging. Stop every old consumer that can access shared local inputs and confirm it has exited, including paused processes and callbacks from stopped or expired jobs. An empty queue cannot prove an old process has released its file. Abandon the rollout before migration if this cannot be established.
2. The new binary runs migration 061 on startup. Preflight refuses any running local-only audio job, including expired leases. The migration repeats that check under lock. If a claim races preflight and leaves a dirty version, keep intake closed, inspect the database and obtain explicit recovery approval. Never force a version to bypass the check. After the upgrade only workers that supply a fresh claim token can take a local input. PostgreSQL cannot cancel an unlink already scheduled in an older process. Verify clean version 61, the running revision and database readiness. Wait until all old consumers have exited before restoring admission. A public maintenance page alone does not stop background workers.
3. Verify health, processing, cancellation and retry on authorized inputs. Inspect usage and notification counts. A late callback cannot publish after cancellation. Delete returns unused manual summary slots in the same transaction. If the last policy check refuses after a reservation commits, the charge is released only when every overlapping attempt has refused. Verify both callback orders and the case where one worker actually dispatched.

### Rollback

The previous schema-60 binary declines to start against a newer schema. Never roll back only the binary while version 61 is active.

1. Keep admission closed, stop automatic restarts of version 61, and drain or stop all consumers. Check for in-flight dispatch and reconcile uncertain charges before restarting.
2. With schema rollback authorization, verify the target database, confirm it is clean at 61 and run `make migrate-down` exactly once from the #178 tree with the approved target configured in `DATABASE_URL`. The schema-60 tree lacks the 061 down migration. Verify the version is clean. This removes the processing triggers, lease tokens, usage reference counts, batch notification claim and source revision counter. Retain the job history, audio, transcripts, and usage totals.
3. Start the verified pre-upgrade build, confirm readiness and worker inventory, and reopen admission. Never roll back below the #174 cutoff protections.

## Results computed from an earlier transcript (#151)

Issue: [#151](https://github.com/Shimizu-Technology/media-tools-api/issues/151) (`p1.10`)

**Rule:** a summary, title, layout, citation or chat answer computed from an older published transcript never appears, is stored as current, or is reused as context after a newer transcript is published. Only a committed replacement invalidates anything. Starting, stopping or rejecting a retry changes nothing.

- **Summary, title and layout** carry the `source_revision` they read. The save locks the recording, compares the revision and writes in one transaction (`requireAudioRevisionTx`). Publication also revokes their jobs, so the revision check is a second, direct guard.
- **A request for a new summary** writes the handler's earlier copy of the row, including the previous summary text. It now requires the same revision, so it cannot put old text back.
- **Generated titles** return to the original file name on replacement. A name a person chose (`title_manually_set`) is never changed.
- **Item and collection answers** are saved with `SaveChatTurn`, which takes a shared lock on every recording the question covered and refuses if any revision moved. The API answers 409 `source_changed` and saves nothing. A check before each provider call avoids paying for an answer that could not be saved.
- **Earlier answers are kept** and returned in `superseded_messages`. They are never sent to the model.

There is no "based on revision" column. An answer can only be saved while its transcript is current, and answers and passages are both stamped with the database clock after taking the recording's row lock. An answer older than the current passages therefore came from a replaced transcript. Adding a column was rejected because servers from before this change read `transcript_chat_messages` with `SELECT *` and fail on a column they do not know, which would break chat during a rolling deploy or after a code rollback.

`source_revision` now also counts a transcript from before migration 061. So 1 always means a first result, and 2 or more always means a replacement.

### Rolling back this change

No schema change is involved, but an older server does not know that kept answers can be out of date. It would show them as current and send them to the model. After the older server is running everywhere, and with the target database confirmed, remove them. The older server deleted them at publication, so this matches its own behavior:

```sql
DELETE FROM transcript_chat_messages m
USING transcript_chat_sessions s, audio_transcriptions a
WHERE m.session_id = s.id AND s.item_type = 'audio' AND a.id = s.item_id
  AND a.source_revision >= 1
  AND m.created_at < (SELECT MIN(p.created_at) FROM media_segments p
                      WHERE p.item_type = 'audio' AND p.item_id = a.id);
```

Collection conversations are left alone. The older server never separated them, so they return to how they worked before.
