# Batched Media Segment Evidence Writes

Issue: [#149](https://github.com/Shimizu-Technology/media-tools-api/issues/149) (`p1.08`)

## Problem

`replaceMediaSegmentsTx` previously inserted each evidence passage in a separate `INSERT INTO media_segments ... RETURNING id, created_at` statement. On long recordings, videos, or PDFs with thousands of segments, finalization paid one database network round trip per row (3,000+ round trips for a 3,000-passage transcript), stretching finalization to over a minute under realistic hosted PostgreSQL RTT.

## Design

`replaceMediaSegmentsTx` in `internal/database/media_segments.go` now batches non-blank passages into multi-row `INSERT` statements of up to **500 rows** (`mediaSegmentBatchSize = 500`):

- All callers replace segments inside the caller's transaction. The replacement takes a per-item advisory lock, sets transaction-local `app.segment_parent`, then deletes and inserts rows. Readers see the old rows until commit.
- Audio finalization checks the job lease and increments `source_revision`. Transcript completion checks a lease on its leased path. PDF creation inserts its parent in the same transaction without a job lease. Legacy backfill locks the parent, verifies its text and checks for existing segments. It checks the job lease when a worker supplies one.
- **Database fencing preserved**: `enforce_media_segments_fence` continues to fire on every `DELETE` and `INSERT`, enforcing `app.segment_parent`, active audio `app.job_lease_token`, and deletion precedence.
- **Blank skipping and ordinal gaps**: Whitespace-only passages are skipped before batching and are never mutated; non-blank passages keep their original slice index as `ordinal` so gaps and playback/page ordering remain identical.
- **Ordinal-keyed `RETURNING` mapping**: Each batch returns `ordinal, id, created_at` and maps returned metadata back to `&segments[ordinal]` strictly by `ordinal`, rejecting unexpected, duplicate, or missing ordinals.
- **Protocol compatibility**: Multi-row `VALUES` shares `$1` (`item_type`), `$2` (`item_id`) and `$3` (`created_at`, the publication time) across rows in the batch and binds scalar parameters per row (`3 + 500 * 5 = 2,503` parameters max, well under PostgreSQL's 65,535 limit). PostgreSQL infers target column types directly from the `INSERT` column list in both `simple` (`QueryExecModeSimpleProtocol`) and prepared-statement (`QueryExecModeCacheStatement`) modes.
- **Atomic rollback**: Any failure in any batch (constraint violation, lease loss, cancellation) returns immediately so the caller's `defer tx.Rollback()` restores the prior parent row, `source_revision`, job lease state, and prior `media_segments` rows intact.

## Before vs. After Measurements

Measured on the real Go audio finalization path (`DB.CompleteAudioTranscriptionWithSegmentsWithLease`) against an isolated local PostgreSQL 16.11 instance using generated ~10-word, 3-second synthetic passages, through a loopback TCP proxy adding either 0 or 20 ms once per client-to-server direction change. Each cell is one observation. Each protocol and delay pair starts with a fresh pool and a warm connection. The 100, 1,000 and 3,000 row runs share that pool in order, so prepared statements can be reused across sizes. These measurements cover the final database transaction only. The proxy does not limit bandwidth. The generated passages are about 80 bytes each, so the timings do not predict performance for page-sized PDF passages.

| Protocol | RTT | Rows | Before Elapsed | After Elapsed | Speedup | Before SQL Queries / Turns | After SQL Queries / Turns |
|---|---:|---:|---:|---:|---:|---:|---:|
| `simple` | 0 ms | 100 | 32.1 ms | 14.6 ms | 2.2x | 117 / 117 | 18 / 18 |
| `simple` | 0 ms | 1,000 | 176.0 ms | 59.4 ms | 3.0x | 1,017 / 1,017 | 19 / 19 |
| `simple` | 0 ms | 3,000 | 464.6 ms | 225.6 ms | 2.1x | 3,017 / 3,017 | 23 / 23 |
| `simple` | 20 ms | 100 | 2,510.9 ms | 393.6 ms | 6.4x | 117 / 117 | 18 / 18 |
| `simple` | 20 ms | 1,000 | 21,966.2 ms | 444.1 ms | 49.5x | 1,017 / 1,017 | 19 / 19 |
| `simple` | 20 ms | 3,000 | 66,516.7 ms | 657.9 ms | 101.1x | 3,017 / 3,017 | 23 / 23 |
| `cache_statement` | 0 ms | 100 | 35.5 ms | 23.7 ms | 1.5x | 117 / 127 | 18 / 28 |
| `cache_statement` | 0 ms | 1,000 | 127.2 ms | 78.2 ms | 1.6x | 1,017 / 1,017 | 19 / 20 |
| `cache_statement` | 0 ms | 3,000 | 342.3 ms | 168.5 ms | 2.0x | 3,017 / 3,017 | 23 / 23 |
| `cache_statement` | 20 ms | 100 | 2,734.5 ms | 596.6 ms | 4.6x | 117 / 127 | 18 / 28 |
| `cache_statement` | 20 ms | 1,000 | 21,897.8 ms | 542.7 ms | 40.4x | 1,017 / 1,017 | 19 / 20 |
| `cache_statement` | 20 ms | 3,000 | 68,310.4 ms | 720.0 ms | 94.9x | 3,017 / 3,017 | 23 / 23 |

Notes:
- The 17 fixed queries in `CompleteAudioTranscriptionWithSegmentsWithLease` cover transaction begin/commit, lease locking, revoking prior derivative jobs, updating `audio_transcriptions`, segment advisory lock + delete, clearing chat/checkpoints, waveform/enrichment checks, and completing the job lease.
- For 3,000 rows, segment inserts drop from 3,000 statements to 6 statements (total 23 queries), bringing 20 ms RTT finalization from ~67–68 s down to ~0.66–0.72 s (well under the 15 s target).

## Reproducing Measurements

Use isolated checkouts of `75887257675d047e15be28566afa3cd22c81510c` (before) and `356e4ddf2db0f9f1b788e8eedb7d10d736de67a2` (after). In the before checkout only, copy the measurement harness from the after revision with the following command. This leaves the original writer unchanged.

```bash
git show 356e4ddf2db0f9f1b788e8eedb7d10d736de67a2:internal/database/media_segments_bench_test.go > internal/database/media_segments_bench_test.go
```

The current regression test wraps the connection that pgx opens and checks the measured turns. This also covers Unix sockets. The table above used the TCP proxy at the pinned revisions, so use TCP to reproduce it.

Use a fresh, disposable Media Tools test database on local PostgreSQL 16 for each run. Verify the target before running the command below in each checkout. The harness applies migrations and creates synthetic records.

```bash
RUN_MEDIA_SEGMENT_BENCH=1 \
TEST_DATABASE_URL="postgres://postgres@127.0.0.1:<port>/media_tools_test_149?sslmode=disable" \
go test -count=1 -v -run TestMeasureMediaSegmentFinalization ./internal/database
```

## Rollout and Risk

- **No database migrations**: Uses the existing `media_segments` table and `enforce_media_segments_fence` trigger.
- **Two-way door**: Reverting the Go binary immediately restores single-row inserts with no schema or data rollback required.
- **Frontend**: No frontend files changed; Netlify production rebuild is skipped.
