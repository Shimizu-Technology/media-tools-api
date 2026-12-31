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
  - **Updated clients** send `canonical_name` (alongside `name` for backward compatibility). The server trims outer whitespace and preserves all other text in `canonical_name`. The limit is 500 Unicode code points, matching the database.
  - **Older clients** (such as pre-update iOS `RenameRecordingSheet`, which prefills the displayed `title`) send only `name`. The server removes one marked warning even after repair or when the user has inserted text ahead of it. It also removes the paired markers left around edits. A plain `[Partial transcript]` typed by the user stays in the title. A lone joiner may be meaningful in another language, so the server leaves it alone. If a client removes both markers, the remaining words cannot be distinguished from user text.

## Export Semantics

- **Markdown (`format=md`, human-facing):** Keeps the canonical `# <original_name>` heading and untouched summary/transcript words, and inserts a separate blockquote warning before `## Summary` and `## Full Transcript` with exact missing ranges (or an explicit note when timecodes are unavailable) and a link to the recording. Each range links to its start in seconds, including fractions, using `/app/items/audio/<id>?t=<seconds>`. Links use the first configured HTTPS web origin in `CORS_ORIGIN`, falling back to HTTP for development or a relative path if neither exists. A recording link still requires access to the item.
- **Plain text (`format=txt`, raw machine/text output):** Preserves the verbatim transcript words without mutating the body. Coverage status is exposed via the `X-Media-Tools-Transcript-Coverage` HTTP header (`partial`, `complete`, or `unknown`).
- **JSON exports (`format=json`) and `audio.completed` webhooks** include `coverage`, `quality_warning` and `omitted_ranges` when available. For partial recordings, `title` includes the display warning and invisible markers. Read `original_name` for the canonical name and `transcript_text` for the unmodified transcript.

## Known Older-Client, Cache, and Historical Export Limits

1. **Cached mobile/web data:** Items already cached locally on an older iOS or Android device before the server update will not show the compatibility label until the client refreshes from the API. After a repair, cached Spotlight results and old notification titles can keep the warning.
2. **Client-generated exports on older iOS/Android builds:** Older apps build downloads locally and omit structured coverage and gap times. In iOS at `a3fffc1`, the filename, Markdown heading and JSON title include the displayed label and invisible markers. The plain text body has no warning. Use web or API exports for clean filenames and Markdown gap links.
3. **Historical exports and synced notes:** Files exported or synced before this change are never modified or renamed automatically. Re-exporting from the web app or API produces the updated Markdown/JSON notices while keeping canonical filenames.
4. **Older `mta` CLI binaries:** Pre-update `mta` binaries (before #153) ignore `quality_warning`, `omitted_ranges`, and `coverage` in `mta transcribe`, `mta items get`, and `mta sync`, while `mta items list` and `mta collection` emit the server's `title` label (including invisible markers in JSON). Match records by ID and use `original_name` / `canonical_title`, or upgrade `mta`. Updated `mta` binaries warn on `stderr` before returning raw `mta transcribe` stdout, emit structured `coverage` in JSON, explain `mta items get` retrieval on failed/timed-out retries with retained results, use canonical titles for new sync filenames, and update existing synced notes in place (removing stale warnings after repair without renaming existing files). Existing sync filenames created by older binaries may still retain an older warning prefix until renamed manually.
5. **Older third-party API/webhook consumers:** Consumers that ignore additive fields (`coverage`, `canonical_title`, `X-Media-Tools-Transcript-Coverage`) continue to function without breakage, but must inspect `coverage.is_partial` (or `quality_warning` / `omitted_ranges`) before treating a transcript or summary as complete.
6. **Long titles on older iOS:** The rename sheet counts the displayed warning against its 500-character limit before the server sees the edit. For example, 495 ASCII characters become 519 in the Swift editor. For a long title, replace the entire displayed value with the intended name or rename on the web. No title is automatically shortened.
