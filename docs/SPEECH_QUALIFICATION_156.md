# Speech Provider Qualification Preparation (Issue #156)

Refs #156. This document records the **Phase 1 continuity preparation and
offline qualification baseline** for replacing OpenAI `whisper-1` before its
scheduled **February 26, 2027** shutdown, and prepares **Phase 2 J1** live
comparisons.

> **Status:** Offline preparation and scoped documentation verification only.
> **No live provider calls, no paid spend, no private recordings, no human
> reference sign-offs, no candidate rankings, and no production route changes
> have been made.** A small live trial is conditionally approved for generated
> fixtures only; account-level data controls, separate trial credentials/keys,
> local alignment execution, and pre-dispatch validation remain open gates.

---

## 1. Scoped OpenAI Routes & Out-of-Scope Candidates

All live provider routes below are currently **`UNAVAILABLE`** in the offline
qualification pack. Where a provider does not publish a static dated response
identifier, any future live run must capture and pin the actual returned model
identifier or flag the run `unverified_model`.

| Route ID | Current Status | Model / Retirement | Timestamps & Diarization | Notes & Verification Gates |
| --- | --- | --- | --- | --- |
| `openai-whisper-1` | **UNAVAILABLE** (scoped live baseline once gates pass) | `whisper-1` — deprecated; scheduled shutdown **February 26, 2027** (alongside `gpt-4o-transcribe`, `gpt-4o-mini-transcribe`, `gpt-4o-transcribe-diarize`, and `/v1/audio/translations`) | Supports native segment/word timestamps via `verbose_json` + `timestamp_granularities[]`; no native speaker diarization (must score `0` on multi-speaker attribution, never imputed). | Verify current OpenAI organization data-control settings for `/v1/audio/transcriptions` (no model training, no abuse-monitoring retention, no application-state retention) and official pricing before any live dispatch. |
| `openai-gpt-transcribe-local-align` | **UNAVAILABLE** (scoped Phase 1 continuity candidate once gates pass) | `gpt-transcribe` — OpenAI's documented file-transcription replacement (not on the Feb 26, 2027 shutdown list). Actual returned model ID must be recorded and pinned per live run. | `gpt-transcribe` returns text/JSON without `verbose_json` timestamps or diarization. Requires a separate **local forced-alignment** step for playback citations (and scores `0` on multi-speaker attribution unless a separate diarizer is evaluated). | **Local forced alignment has not run yet.** Speech step uses `/v1/audio/transcriptions` (same account-level data-control verification required); alignment runs locally with zero third-party transfer. Review existing app privacy wording naming "OpenAI Whisper" before any production cutover. |
| `deepgram-nova-3` | **UNAVAILABLE** (out of current trial scope) | Out of scope for Phase 1 continuity trial | Not evaluated offline or live | New third-party provider destination. Blocked pending separate official terms/pricing/retention verification, updated web/iOS/Android disclosures, fresh provider-specific opt-in, and server-verifiable authorization. |
| `assemblyai-stt-3-7` | **UNAVAILABLE** (out of current trial scope) | Out of scope for Phase 1 continuity trial | Not evaluated offline or live | New third-party provider destination. Blocked pending separate official terms/pricing/retention verification, updated web/iOS/Android disclosures, fresh provider-specific opt-in, and server-verifiable authorization. |

### Official OpenAI Documentation Sources

- OpenAI Deprecations Calendar: <https://developers.openai.com/api/docs/deprecations>
- OpenAI Speech-to-Text Guide: <https://developers.openai.com/api/docs/guides/speech-to-text>
- OpenAI API Data Controls ("Your Data"): <https://developers.openai.com/api/docs/guides/your-data>
- OpenAI API Pricing: <https://openai.com/api/pricing/>

---

## 2. Local Forced Alignment Status

Because `gpt-transcribe` does not return `verbose_json` segment or word
timestamps, running `gpt-transcribe` alone fails Media Tools playback citation
requirements. A local forced-alignment stage is therefore required as part of
the `openai-gpt-transcribe-local-align` candidate.

- **Current state:** **Not yet run.** No local forced-alignment binary or model
  has been executed or benchmarked on the generated pack yet.
- **Candidate approach to evaluate:** Local Wav2Vec2 CTC forced alignment
  (for example, PyTorch TorchAudio `torchaudio.functional.forced_align`,
  <https://pytorch.org/audio/stable/tutorials/forced_alignment_tutorial.html>).
  Verify package licenses, runtime dependencies, memory footprint, and CPU
  latency before integrating into the benchmark runner.
- **Required invariants once integrated:**
  - Runs locally on our own host/worker with zero third-party network transfer.
  - Preserves spoken words verbatim (never rewrites transcript text).
  - Counts full alignment wall-clock latency in `elapsed_ms` /
    `extra_processing_sec` and any retries/failures in total run metrics.

---

## 3. Matched Generated-Fixture Pack (Offline)

The offline generator lives at
[`scripts/generate-speech156-fixtures.py`](../scripts/generate-speech156-fixtures.py)
with cross-platform stub-synthesis regression tests in
[`scripts/test_generate_speech156_fixtures.py`](../scripts/test_generate_speech156_fixtures.py).

It synthesizes local audio offline using macOS `say` + `ffmpeg`/`ffprobe` with
zero network calls and enforces strict path safety:
- Requires a **brand-new output directory** outside any Git checkout.
- Rejects preexisting paths, symlinks (including symlinked parents), and any
  path inside any Git checkout before creating or modifying any files.
- Never deletes caller paths (`shutil.rmtree` is not used) and has no in-repo
  bypass flag.

### Sample Coverage (9 Matched Synthetic Samples)

- **Group A (Short voice memos & technical dictation, `m4a`, 24–26s):**
  `A1` (dev), `A2` (dev), `A3` (heldout) — Guam place names (`Hagatna`,
  `Tamuning`, `Dededo`), figures (`1,250`, `-300`, `4,800`), ranges (`10-20`),
  spoken-year alias (`twenty twenty seven` / `2027`), technical terms
  (`PostgreSQL`, `TLS`).
- **Group B (Longer single-speaker with silence controls & restarts, `wav`, 150–180s):**
  `B1` (dev, 3 excerpts + 2 silence controls), `B2` (heldout, 2 excerpts + 1
  silence control). Generator verifies no synthesized speech intersects any
  silence control window.
- **Group C (Overlapping multi-speaker meetings with dates & assignments, `m4a`, 65–75s):**
  `C1` (dev), `C2` (heldout). Generator enforces two distinct local voices for
  `S1`/`S2` and verifies actual measured cross-speaker overlap after synthesis.
- **Group D (Noisy speech with Guam place names & checked inaudible spans, `mp3`, 50–55s):**
  `D1` (dev), `D2` (heldout) — deterministic seeded `anoisesrc` pink noise bed
  plus an 8s high-noise inaudible span.

### Honesty, Reproducibility, and Held-Out Limits

- **No human sign-off:** Generated references always emit `"checked": false`
  and `"checked_by": ""` (there is no auto-approval flag). `mtbench` flags
  `"some reference excerpts are not human-checked"` and keeps `complete=false`
  and `ranking=none`.
- **Estimated anchors:** Generated reference `anchors` are uniform linear
  estimates across each turn's measured duration. They are **not** verified
  word-level alignments and must be reviewed separately by a human on the
  pinned audio files before setting `checked: true`.
- **Offline-only approved destinations:** Each sample's `destinations` list
  contains **only** the four offline fixture control IDs. Real provider routes
  are never pre-approved in this offline manifest and remain declared
  `unavailable`.
- **Reproducibility limits:** While script text, turn offsets, and `ffmpeg`
  `anoisesrc` seeds are deterministic, exact audio bytes and SHA-256 hashes can
  still vary across macOS releases, installed `say` voice versions, and
  `ffmpeg`/codec builds. Reproducibility is established per generated pack by
  pinning `manifest.json` with `manifest.sha256`.
- **Held-out set is NOT a blind live set:** Because these synthetic fixtures
  are generated from committed scripts and unsealed (`--unseal-heldout`) during
  offline debugging and verification, they cannot serve as a blind held-out
  live evaluation set. Any live evaluation requires separately cleared/fresh
  held-out sources that remain sealed until final confirmation.

### Offline Controls vs. Provider Measurements

The four `fixture` candidates below are **offline synthetic controls only**.
Their `cost_micro_usd` and `elapsed_ms` values are **fabricated test inputs**
used solely to exercise `mtbench` scoring, capability accounting, and
disqualification gates — they are **not** provider quotes, prices, or measured
latencies.

| Control ID | Purpose (Offline Control Only — Not Provider Evidence) | Expected `mtbench` Behavior |
| --- | --- | --- |
| `control-exact` | Ideal upper-bound control (exact words, word timestamps, speakers, declared gaps) | Eligible; high category scores, but remains `complete=false` and `ranking=none` while `checked=false` |
| `control-whisper-shape` | Exercises single-speaker-output capability shape (timestamps yes, diarization no) | Eligible; `speakers` explicitly marked unsupported and scored `0.0` |
| `control-gpt-no-align` | Exercises unaligned text-only output shape (no word timestamps, coarse span) | `timing` and `speakers` scored `0.0`; **DISQUALIFIED** on `B1`/`B2` (silence) and `D1`/`D2` (inaudible) because a coarse span straddles silence/inaudible windows |
| `control-disq-checks` | Negative control with fabricated amount (`A1`), hidden omission (`B1`), inaudible speech (`D1`), silence hallucination (`B2`), and out-of-range citation (`D2`) | **DISQUALIFIED** on both `dev` and `heldout` splits |

### Reproducing the Offline Pack and Verification Locally

```bash
# OUT must be a brand-new directory outside any Git checkout.
OUT="$(mktemp -d)/speech156-pack"
python3 scripts/generate-speech156-fixtures.py --out "$OUT"

PIN="$(cat "$OUT/manifest.sha256")"
go run ./cmd/mtbench verify --manifest "$OUT/manifest.json" --pin "$PIN"
go run ./cmd/mtbench run    --manifest "$OUT/manifest.json" --pin "$PIN"
go run ./cmd/mtbench run    --manifest "$OUT/manifest.json" --pin "$PIN" --split all --unseal-heldout --json "$OUT/report.json"
go run ./cmd/mtbench show   --manifest "$OUT/manifest.json" --pin "$PIN" --candidate control-exact --sample C1
```

---

## 4. Open Gates Before Any Live Trial (Phase 2 J1)

A small live trial is conditionally approved for **generated fixtures only**;
no live dispatch is permitted until every gate below is closed:

1. **Account-level data controls:** Verify OpenAI organization settings for
   `/v1/audio/transcriptions` (no training, no abuse-monitoring retention, no
   application-state retention) and verify current official pricing before
   dispatch.
2. **Separate trial credentials & budget guard:** Provision separate trial API
   credentials and ensure all live adapters execute strictly through
   `Gate.Execute` (which wraps `GuardedTransport` for permit enforcement,
   budget reservation, and settlement).
3. **Local forced-alignment runner:** Implement and test the local forced
   alignment stage for `openai-gpt-transcribe-local-align`, measuring real
   wall-clock latency, memory, alignment accuracy, and word preservation.
4. **Human reference verification & fresh blind held-out set:** Human-review
   references and estimated anchor times on pinned actual audio (setting
   `checked: true` + reviewer code), and prepare separately cleared
   representative samples (including a sealed blind held-out split) before any
   production route recommendation.
5. **Disclosure, consent, and cutoff safety:** Review existing privacy copy
   before switching even within OpenAI; keep third-party providers isolated
   until separate disclosure/consent approval ships; keep the February 26, 2027
   speech cutoff active regardless of whether a replacement qualifies.
