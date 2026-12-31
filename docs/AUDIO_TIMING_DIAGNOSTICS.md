# Audio Processing Server Timing Diagnostics

Issue: [#147](https://github.com/Shimizu-Technology/media-tools-api/issues/147) (`p1.06`)

**Server-side timings only** (`server_timings_only`), from server acceptance through a readable transcription result and optional summary completion.

## Overview

Media Tools tracks bounded, short-lived, privacy-safe server timing diagnostics in process memory for recent audio recordings. No additional infrastructure, external telemetry service, production configuration change, or database schema migration is required.

The server records acceptance at the start of the database transaction that creates the recording and its job, after validation and upload. Only a successful commit contributes a timestamp. The initial queue duration includes that transaction. A worker can claim the new job before the upload handler resumes, so the tracker reconciles those callbacks using the original timestamp.

Each recording trace separates six processing stages plus two end-to-end server totals.

| Stage / Total | What it measures |
| --- | --- |
| `queue` | Time from acceptance or the latest observed enqueue to worker claim. On a first claim the job creation timestamp is a fallback. Queue time includes the scheduled retry delay. A recovered retry with no observed requeue time reports `unknown`. |
| `preparation` | Source download from durable storage (if needed), file stat, duration probing (`ffprobe`), transcoding (`ffmpeg`), and splitting into chunks. |
| `provider` | Cumulative time from speech HTTP dispatch through response processing. Each admitted request counts once, including retries. Waiting for a worker slot, reserving usage and sleeping between retries are excluded. |
| `checkpoint` | Chunk hashing and checkpoint lookup/write operations during chunked transcription. Marked `omitted` on single-file transcriptions. |
| `save` | Transcript stitching, quality validation, evidence segment preparation, and atomic DB publication (`CompleteAudioTranscriptionWithSegments`). |
| `summary` | Audio summary generation and publication (`processAudioSummary`). Marked `omitted` when automatic summaries are disabled, or `unknown` if summary has not run. |
| `acceptance_to_readable` | Wall-clock elapsed time from server `accepted_at` to the first observed durable `readable_at` (transcript + evidence saved). |
| `acceptance_to_summary` | Wall-clock elapsed time from server `accepted_at` to the first observed durable `summary_completed_at`. |

## Stage Status Semantics

Every stage object has `{ "status": "...", "duration_ms": <int|null> }`:

- **`observed`**: The stage ran and was measured. `duration_ms` is a non-negative integer (`0` means an actual measured 0 ms, not missing data).
- **`unknown`**: The observation was not available (for example, a recovered recording accepted before process restart, a stage never reached because an earlier stage failed, or a skewed negative duration). `duration_ms` is `null`; the server never invents `0`.
- **`omitted`**: The stage intentionally did not apply to this execution path (for example, `checkpoint` on a single-file recording, `provider` when 100% of chunks resumed from existing checkpoints, or `summary` when automatic summaries are disabled). `duration_ms` is `null`.

## First Attempt vs. Eventual Outcome

Each recording trace and the aggregate report track first-attempt and eventual outcomes separately for both transcription and summary:

- `first_attempt_outcome` vs. `eventual_outcome` (plus `attempt_count`)
- `summary_first_attempt_outcome` vs. `summary_eventual_outcome` (plus `summary_attempt_count`)

Allowed enumerated outcomes: `in_progress`, `succeeded`, `retryable_error`, `failed`, `cancelled`, `unavailable`, `skipped`, `unknown`.

When a recording fails on attempt 1 (for example, a transient provider `503` or a save rollback that preserves prior evidence) and succeeds on attempt 2, `first_attempt_outcome` remains `retryable_error` or `failed` while `eventual_outcome` becomes `succeeded`, and both attempts appear in `attempts`.

The trace shows the latest stage measurements for each kind of job. The end-to-end totals include waits and retries up to the first observed publication. Worker attempts and provider calls use separate counters. One worker attempt can send several speech requests. When the first observed claim is a retry, the durable counters can exceed the number of retained attempts and the missing first outcome stays `unknown`.

Each regenerated summary can get a new job with its own claim counter. If the trace lacks the original recording acceptance after a restart, expiry or eviction, the first summary outcome stays `unknown`. The attempt count then reflects observed attempts and any higher durable claim number, a lower bound on lifetime attempts. The eventual outcome still describes the latest observed attempt. Summary queue times appear in individual attempts. The aggregate queue metric covers transcription.

A job queued only to generate a title when summaries are disabled reports `skipped` without adding a summary attempt. A later title retry cannot overwrite a completed summary.

## Operator Endpoints & Authorization

Both endpoints are owner-only and fail closed for browser users, non-owner API keys, and all scoped agent keys:

- `GET /api/v1/ops/audio/timings?limit=50` — Aggregate stage summaries (`observed`/`unknown`/`omitted` counts plus `min_ms`, `median_ms`, `p95_ms`, `max_ms`), first-attempt vs. eventual outcome tallies, retention bounds, and recent recording traces (most recently updated first; `limit` defaults to `50`, capped at `256`).
- `GET /api/v1/ops/audio/timings/:id` — Detailed timing trace for one opaque `recording_id` (UUID) or `trace_id`. Returns `404` when not found or expired.

Responses always include `Cache-Control: no-store`.

Example query using the configured owner API key:

```bash
curl -sS \
  -H "X-API-Key: $OWNER_API_KEY" \
  "https://<api-host>/api/v1/ops/audio/timings?limit=25" | jq .
```

## Privacy & Retention Bounds

- **Structural exclusion**: Diagnostic records never include filenames, titles, transcript text, summary text, S3 object keys, signed URLs, user emails, API keys, temp file paths, or raw provider/database error messages.
- **Opaque identifiers**: Only opaque `trace_id` and `recording_id` UUIDs are stored. Any non-UUID identifier passed internally is deterministically hashed into `rec_<hex>` before storage.
- **Allow-listed categories**: Outcomes and `error_category` values are strictly allow-listed enums; unrecognized values collapse to `unknown`.
- **Bounded memory & TTL**:
  - Max retained recordings: `256` (oldest entry evicted when full; `retention.evicted_entries` tracks evictions).
  - Max retained attempts per recording: `10` (shared across transcription and summary jobs. The first retained attempt is preserved and `attempts_truncated` counts dropped middle attempts).
  - Retention TTL: `24 hours` from last update (`retention.expired_entries` tracks expirations).

## Synthetic Fixture Evidence

This abridged example uses synthetic test fixtures and replacement IDs. It illustrates two cases.

1. A single-file recording succeeding on attempt 1 with summary (`checkpoint: omitted`).
2. A chunked recording whose attempt 1 failed during `save` (rollback preserving prior evidence), followed by attempt 2 resuming all 4 chunks from checkpoints (`provider: omitted`, `checkpoint: observed`) and succeeding (`first_attempt_outcome: failed`, `eventual_outcome: succeeded`, `summary: unknown` because summary has not run yet).

```json
{
  "generated_at": "2026-12-31T16:00:07.7Z",
  "scope": "server_timings_only",
  "retention": {
    "max_entries": 10,
    "max_attempts_per_recording": 5,
    "ttl_seconds": 3600,
    "retained_entries": 2,
    "evicted_entries": 0,
    "expired_entries": 0
  },
  "first_attempt_outcomes": {
    "failed": 1,
    "succeeded": 1
  },
  "eventual_outcomes": {
    "succeeded": 2
  },
  "summary_first_attempt_outcomes": {
    "succeeded": 1,
    "unknown": 1
  },
  "summary_eventual_outcomes": {
    "succeeded": 1,
    "unknown": 1
  },
  "stage_summaries": {
    "queue": { "observed": 2, "unknown": 0, "omitted": 0, "min_ms": 120, "median_ms": 120, "p95_ms": 300, "max_ms": 300 },
    "preparation": { "observed": 2, "unknown": 0, "omitted": 0, "min_ms": 140, "median_ms": 140, "p95_ms": 850, "max_ms": 850 },
    "provider": { "observed": 1, "unknown": 0, "omitted": 1, "min_ms": 790, "median_ms": 790, "p95_ms": 790, "max_ms": 790 },
    "checkpoint": { "observed": 1, "unknown": 0, "omitted": 1, "min_ms": 120, "median_ms": 120, "p95_ms": 120, "max_ms": 120 },
    "save": { "observed": 2, "unknown": 0, "omitted": 0, "min_ms": 50, "median_ms": 50, "p95_ms": 180, "max_ms": 180 },
    "summary": { "observed": 1, "unknown": 1, "omitted": 0, "min_ms": 620, "median_ms": 620, "p95_ms": 620, "max_ms": 620 },
    "acceptance_to_readable": { "observed": 2, "unknown": 0, "omitted": 0, "min_ms": 1100, "median_ms": 1100, "p95_ms": 5900, "max_ms": 5900 },
    "acceptance_to_summary": { "observed": 1, "unknown": 1, "omitted": 0, "min_ms": 1800, "median_ms": 1800, "p95_ms": 1800, "max_ms": 1800 }
  },
  "recordings": [
    {
      "trace_id": "2c8d3f22-0000-4000-8000-000000000002",
      "recording_id": "00000000-0000-4000-8000-000000000002",
      "first_attempt_outcome": "failed",
      "eventual_outcome": "succeeded",
      "attempt_count": 2,
      "summary_first_attempt_outcome": "unknown",
      "summary_eventual_outcome": "unknown",
      "summary_attempt_count": 0,
      "acceptance_to_readable": { "status": "observed", "duration_ms": 5900 },
      "acceptance_to_summary": { "status": "unknown", "duration_ms": null },
      "stages": {
        "queue": { "status": "observed", "duration_ms": 300 },
        "preparation": { "status": "observed", "duration_ms": 850 },
        "provider": { "status": "omitted", "duration_ms": null },
        "checkpoint": { "status": "observed", "duration_ms": 120 },
        "save": { "status": "observed", "duration_ms": 180 },
        "summary": { "status": "unknown", "duration_ms": null }
      },
      "attempts": [
        {
          "attempt_number": 1,
          "kind": "transcription",
          "outcome": "failed",
          "error_category": "save_error",
          "stages": {
            "queue": { "status": "observed", "duration_ms": 250 },
            "preparation": { "status": "observed", "duration_ms": 900 },
            "provider": { "status": "observed", "duration_ms": 3000 },
            "checkpoint": { "status": "observed", "duration_ms": 110 },
            "save": { "status": "observed", "duration_ms": 190 },
            "summary": { "status": "unknown", "duration_ms": null }
          }
        },
        {
          "attempt_number": 2,
          "kind": "transcription",
          "outcome": "succeeded",
          "stages": {
            "queue": { "status": "observed", "duration_ms": 300 },
            "preparation": { "status": "observed", "duration_ms": 850 },
            "provider": { "status": "omitted", "duration_ms": null },
            "checkpoint": { "status": "observed", "duration_ms": 120 },
            "save": { "status": "observed", "duration_ms": 180 },
            "summary": { "status": "unknown", "duration_ms": null }
          }
        }
      ]
    }
  ]
}
```

## Limitations

1. **Server-side only**: Client capture, local readiness, signing, and upload byte transfer timings are out of scope for Phase 1 (`p1.06`) and will be correlated in Phase 3.
2. **Process-local, ephemeral memory**: Diagnostics are intentionally held in bounded in-memory storage (256 recordings / 24h TTL) to avoid schema changes or extra infrastructure. A server restart clears prior in-memory traces; recordings recovered across restart will report `acceptance_to_readable: unknown` (and `queue: unknown` if no enqueue timestamp was available) rather than inventing values.
3. **Parallel chunk stage durations**: When multiple chunks transcribe concurrently, `provider` and `checkpoint` record cumulative goroutine work across chunks, while `acceptance_to_readable` measures wall-clock elapsed time. As a result, the sum of stage durations on a parallel chunked recording can exceed wall-clock `acceptance_to_readable`.
4. **No live provider or DB profiling in CI**: Timing unit tests use deterministic clocks and synthetic fixtures without hitting paid providers or production databases.
