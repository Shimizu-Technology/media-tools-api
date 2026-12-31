# Partial Transcript Coverage & Client Compatibility

Media Tools surfaces partial audio transcripts consistently across the web app, API responses, webhooks, supported exports, and older iOS/Android/CLI readers without altering stored titles, spoken words, summaries, or processing status.

## Structured Coverage Contract

Audio detail (`GET /api/v1/audio/transcriptions/:id`), list (`GET /api/v1/audio/transcriptions`), search (`GET /api/v1/audio/transcriptions/search`), rename/retry responses, JSON exports, `audio.completed` webhooks, library rows (`GET /api/v1/library/items`), and collection items (`GET /api/v1/collections/:id`) include an additive `coverage` object derived from stored `quality_warning` **or** `omitted_ranges`:

```json
{
  "status": "partial",
  "is_partial": true,
  "warning": "Recovered the usable speech, but omitted 1 low-confidence or silent section(s)...",
  "missing_ranges": [
    { "start": 12.5, "end": 45.0, "reason": "silence" }
  ],
  "missing_count": 1,
  "detail_path": "/app/items/audio/<id>"
}
```

- `status` is `"partial"` when either `quality_warning` is non-empty or `missing_ranges` is non-empty (including retained partial results after a failed retry), `"complete"` when `status == "completed"` with no warning or gaps, and `"unknown"` while pending/processing or failed without partial evidence.
- Stored `original_name`, `transcript_text`, `formatted_transcript_text`, `summary_text`, `status`, `quality_warning`, and `omitted_ranges` are never rewritten.

## Compatibility Display Label & Safe Rename

Older iOS and Android builds (`a3fffc1`) decode `title` before `original_name` on audio detail and display `title` / `item_title` in library and collection lists, without rendering `quality_warning` or `coverage`.

- When `coverage.is_partial` is `true`, the server emits a display-only compatibility label in `title` (and `LibraryItem.title` / `CollectionItem.item_title`): a short visible `[Partial transcript]` prefix bounded by nonprinting, non-whitespace Unicode format characters (`U+2060 U+200C ... U+200C U+2060`).
- Updated clients read `original_name` (on detail) or `canonical_title` (on library/collection rows) for the clean title and render structured `coverage` directly.
- When renaming (`PATCH /api/v1/audio/transcriptions/:id`):
  - **Updated clients** send `canonical_name` (alongside `name` for backward compatibility). The server stores `canonical_name` verbatim without stripping any text.
  - **Older clients** (such as pre-update iOS `RenameRecordingSheet`, which prefills the displayed `title`) send only `name`. The server strips **at most one** sentinel-bounded server decoration prefix—even after a partial recording has been repaired—while never stripping plain user-typed text (including titles that literally start with or equal `[Partial transcript]`).

## Export Semantics

- **Markdown (`format=md`, human-facing):** Keeps the canonical `# <original_name>` heading and untouched summary/transcript words, and inserts a separate blockquote warning before `## Summary` and `## Full Transcript` with exact missing ranges (or an explicit note when timecodes are unavailable) and the `/app/items/audio/<id>` web detail path.
- **Plain text (`format=txt`, raw machine/text output):** Preserves the verbatim transcript words without mutating the body. Coverage status is exposed via the `X-Media-Tools-Transcript-Coverage` HTTP header (`partial`, `complete`, or `unknown`).
- **JSON (`format=json`, machine output):** Serializes the full `AudioTranscription` including `coverage`, `quality_warning`, `omitted_ranges`, and untouched `original_name` / `transcript_text`.

## Known Older-Client, Cache, and Historical Export Limits

1. **Cached mobile/web data:** Items already cached locally on an older iOS or Android device before the server update will not show the compatibility label until the client refreshes from the API.
2. **Client-generated exports on older iOS/Android builds:** Share/export sheets built directly on-device by older native builds cannot retroactively gain server-side missing-range notices or structured `coverage`; users should open `/app/items/audio/<id>` on the web or update the client.
3. **Historical exports and synced notes:** Files exported or synced before this change are never modified or renamed automatically. Re-exporting from the web app or API produces the updated Markdown/JSON notices while keeping canonical filenames.
4. **Older `mta` CLI binaries:** Pre-update `mta items get` and `mta transcribe` raw output ignore `quality_warning` and `coverage`, while `mta items list` displays the server's `title` label. CLI coverage updates are tracked separately in `#153`.
5. **Older third-party API/webhook consumers:** Consumers that ignore additive fields (`coverage`, `canonical_title`, `X-Media-Tools-Transcript-Coverage`) continue to function without breakage, but must inspect `coverage.is_partial` (or `quality_warning` / `omitted_ranges`) before treating a transcript or summary as complete.
