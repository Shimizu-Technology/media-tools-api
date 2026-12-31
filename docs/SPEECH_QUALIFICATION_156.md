# Speech Provider Qualification Preparation (Issue #156)

Refs #156. This document records the **Phase 1 continuity preparation and
offline qualification baseline** for replacing OpenAI `whisper-1` before its
scheduled **February 26, 2027** shutdown, and prepares **Phase 2 J1** live
comparisons.

> **Status:** Offline preparation and public-documentation verification only.
> **No live provider calls, no paid spend, no private recordings, and no
> production route changes have been made.** Live evaluation remains blocked on
> trial approval, human-checked reference sign-off, and account-level terms
> verification.

---

## 1. Verified Provider, Model, Capability, Pricing, and Terms Matrix

All entries below were verified against official public documentation on
**2027-01-01**. Where an exact live response model/snapshot string is not
published as a static dated ID, live runs must capture and pin the actual
returned model identifier or flag the run `unverified_model`.

| Candidate | Status in Jan 4–22 Trial | Model ID / Retirement | Documented Price (USD) | Timestamps | Speaker Diarization | Documented Data Handling / Terms |
| --- | --- | --- | --- | --- | --- | --- |
| **OpenAI Whisper (baseline)** | Planned live baseline (currently **UNAVAILABLE** offline) | `whisper-1` — deprecated; **shutdown Feb 26, 2027** (alongside `gpt-4o-transcribe`, `gpt-4o-mini-transcribe`, `gpt-4o-transcribe-diarize`; `gpt-4o-mini-transcribe-2025-03-20` shuts down Jan 20, 2027) | **$0.006 / min** ($0.36 / hr; 6,000 micro-USD/min), billed to nearest second | Native via `verbose_json` + `timestamp_granularities[]` (segment & word) | **Unsupported** (scores 0 on multi-speaker attribution; never imputed) | `/v1/audio/transcriptions`: **No** model training by default; **None** abuse-monitoring retention; **None** application-state retention. 25 MB upload limit. |
| **OpenAI GPT-Transcribe + Local Forced Alignment** | Planned live continuity candidate (currently **UNAVAILABLE** offline) | `gpt-transcribe` — current file-transcription model (not on Feb 26, 2027 shutdown list). Live response version must be recorded & pinned per run. | **$0.0045 / min** ($0.27 / hr; 4,500 micro-USD/min) for OpenAI + **$0 API / local compute** for forced alignment (measure wall-clock runtime & worker CPU separately) | **Not native** (`gpt-transcribe` supports `json` / `text` only; rejects `verbose_json`, `srt`, `vtt`, `diarized_json`, `timestamp_granularities[]`). **Requires separate local forced alignment** for playback citations. | **Unsupported** natively (no `diarized_json` on `gpt-transcribe`; scores 0 unless a separate local diarizer is evaluated) | Speech step uses `/v1/audio/transcriptions` (same no-training / None abuse-monitoring / None application-state terms). Local alignment runs on our own worker with **zero third-party data transfer**. Note: current app privacy copy (`PrivacyPage.tsx`) names "OpenAI Whisper" and must be reviewed before production cutover. |
| **Deepgram Nova-3** | **UNAVAILABLE** (out of Jan 4–22 trial per `config-round.md`) | `nova-3` (monolingual / multilingual) | Pre-recorded: ~$0.0043/min mono ($0.258/hr), ~$0.0052/min multi ($0.312/hr), billed per second | Native word timestamps + `utterances=true` | Native (`diarize=true` / `diarize_model`) | **Default Model Improvement Program (MIP) trains on data** unless opted out via `mip_opt_out=true` and account-wide Zero Data Retention. Introduces a **new third-party provider destination**: blocked pending updated web/iOS/Android disclosures, fresh provider-specific opt-in, and server-verifiable authorization. |
| **AssemblyAI STT-3.7** | **UNAVAILABLE** (out of Jan 4–22 trial per `config-round.md`) | `AssemblyAI-STT-3.7` (with `Universal-2` fallback) | Pre-recorded: **$0.21 / hr** ($0.0035/min), pro-rated per second; speaker diarization is an add-on | Native word-level timestamps | Available as add-on | **Pre-recorded async API lacks default Zero Data Retention**: audio deleted in 24–48h, transcripts retained 30 days by default (paid TTL can shorten to 1h or manual API deletion; model-training opt-out required). Conflicts with current no-application-state promise and introduces a **new third-party provider destination**. |

### Official Documentation Sources

- OpenAI Deprecations Calendar: <https://developers.openai.com/api/docs/deprecations>
- OpenAI Speech-to-Text Guide: <https://developers.openai.com/api/docs/guides/speech-to-text>
- OpenAI API Data Controls ("Your Data" / endpoint retention matrix): <https://developers.openai.com/api/docs/guides/your-data>
- OpenAI API Pricing: <https://openai.com/api/pricing/>
- PyTorch TorchAudio Forced Alignment (`torchaudio.functional.forced_align`, BSD-3-Clause): <https://pytorch.org/audio/stable/tutorials/forced_alignment_tutorial.html>
- WhisperX Forced Alignment (Wav2Vec2 CTC alignment stage, BSD-2-Clause): <https://github.com/m-bain/whisperX>
- `ctc-forced-aligner` (lightweight Wav2Vec2/HuBERT/MMS CTC aligner, BSD-2-Clause): <https://github.com/MahmoudAshraf97/ctc-forced-aligner>
- Deepgram Pricing, Utterances, Diarization, and Data Privacy / ZDR (`mip_opt_out`): <https://developers.deepgram.com/docs/utterances>, <https://developers.deepgram.com/docs/diarization>, <https://deepgram.com/pricing>
- AssemblyAI Model Selection, Pricing, and Data Retention / TTL: <https://www.assemblyai.com/docs/pre-recorded-audio/select-the-speech-model>, <https://www.assemblyai.com/pricing>

---

## 2. Local Forced Alignment Candidate Assessment

Because `gpt-transcribe` returns text (`json` / `text`) without `verbose_json`
segment or word timestamps, **running `gpt-transcribe` alone fails Media Tools
playback citation requirements**. A local forced-alignment step is therefore
part of the `openai-gpt-transcribe-local-align` candidate and must be measured
end-to-end (runtime, memory, failure modes, and alignment accuracy):

1. **Primary local candidate:** Wav2Vec2 CTC forced alignment (`torchaudio.functional.forced_align` / `ctc-forced-aligner` / WhisperX alignment stage).
   - **Privacy:** Runs locally on our own worker/host; zero audio or transcript bytes leave our infrastructure for alignment.
   - **Cost:** $0 external API spend; local CPU/RAM compute and wall-clock latency are counted in `elapsed_ms` and `extra_processing_sec` during benchmark runs.
   - **Word-preservation invariant:** Alignment must locate spoken words only and never rewrite transcript text (enforced by `mtbench`'s `hasCompleteWords` check).
   - **Risks to measure in live trial:** Alignment drift on long (>30 min) recordings, overlapping speakers, noisy Guam place names, and CPU-only latency on Render workers.

---

## 3. Matched Generated-Fixture Pack (Offline)

The reproducible generator lives at [`scripts/generate-speech156-fixtures.py`](../scripts/generate-speech156-fixtures.py).
It synthesizes local audio offline using macOS `say` + `ffmpeg`/`ffprobe` with
zero network calls and refuses to write audio inside the Git repository.

- **Groups & Splits (9 matched samples covering all 4 protocol groups, dev + sealed heldout):**
  - **Group A (Short voice memos & technical dictation, `m4a`, 24–26s):** `A1` (dev), `A2` (dev), `A3` (heldout) — Guam place names (`Hagatna`, `Tamuning`, `Dededo`), amounts (`1,250`, `-300`, `4,800`), numeric ranges (`10-20`), spoken-year alias (`twenty twenty seven` / `2027`), technical terms (`PostgreSQL`, `TLS`).
  - **Group B (Longer single-speaker with silence controls & restarts, `wav`, 150–180s):** `B1` (dev, 3 checked excerpts + 2 silence controls), `B2` (heldout, 2 checked excerpts + 1 silence control).
  - **Group C (Overlapping multi-speaker meetings with dates & assignments, `m4a`, 65–75s, 2 distinct voices):** `C1` (dev), `C2` (heldout) — deliberate `ffmpeg amix` overlapping turns, dates, owners, and dollar figures.
  - **Group D (Noisy speech with Guam place names & checked inaudible spans, `mp3`, 50–55s):** `D1` (dev), `D2` (heldout) — background pink noise + 8s high-noise inaudible span requiring gap declaration or silence.
- **Audio location:** Written outside Git to the private work folder's `evidence/speech156/` directory.
- **Human-check honesty:** Generated references default to `"checked": false, "checked_by": ""` so `mtbench` flags `"some reference excerpts are not human-checked"` and keeps `complete=false` / `ranking=none` until human review is completed.

### Reproducing the Offline Pack and Verification Locally

```bash
OUT="/path/to/private/evidence/speech156"
python3 scripts/generate-speech156-fixtures.py --out "$OUT"

PIN="$(cat "$OUT/manifest.sha256")"
go run ./cmd/mtbench verify --manifest "$OUT/manifest.json" --pin "$PIN"
go run ./cmd/mtbench run    --manifest "$OUT/manifest.json" --pin "$PIN"
go run ./cmd/mtbench run    --manifest "$OUT/manifest.json" --pin "$PIN" --split all --unseal-heldout --json "$OUT/report.json"
go run ./cmd/mtbench show   --manifest "$OUT/manifest.json" --pin "$PIN" --candidate control-exact --sample C1
```

### Offline Control Definitions (Not Provider Evidence)

| Control ID | Purpose | Expected `mtbench` Behavior |
| --- | --- | --- |
| `control-exact` | Ideal upper-bound control (exact words, word timestamps, speakers, declared gaps) | Eligible; near-100 category scores (remains `complete=false` while `checked=false`) |
| `control-whisper-shape` | Mimics `whisper-1` capability shape (timestamps yes, diarization no) | Eligible; `speakers` explicitly flagged unsupported and scored `0.0` |
| `control-gpt-no-align` | Mimics `gpt-transcribe` without local alignment (no word timestamps, coarse span) | `timing` and `speakers` scored `0.0`; **DISQUALIFIED** on `B1`/`B2` (silence) and `D1`/`D2` (inaudible) because a coarse full-file span straddles silence/inaudible windows — demonstrating why local forced alignment is mandatory |
| `control-disq-checks` | Negative control with fabricated amount (`A1`), hidden omission (`B1`), inaudible speech (`D1`), silence hallucination (`B2`), and out-of-range citation (`D2`) | **DISQUALIFIED** on both dev and heldout splits |

---

## 4. Required Pre-Live Checklist & Limitations for Lead Handoff (Phase 2 J1)

Before any live speech benchmark or production route decision:

1. **Trial approval & hard cap (`config-round.md`):** Confirm the US$10 total trial cap through Jan 22, 2027 (Guam time) and separate trial credentials; verify budget guard (`internal/benchmark/ledger.go` + `gate.go`) is merged and active.
2. **Account-level terms check:** Verify OpenAI organization data-control settings for `/v1/audio/transcriptions` (no training, None abuse-monitoring retention, None application-state retention) before dispatching any sample.
3. **Live adapter & local aligner integration:** Implement live `whisper-1` and `gpt-transcribe` + local forced-alignment adapters behind `Gate.Authorize` / `GuardedTransport`, capturing exact returned model IDs, retries, alignment runtime, and total micro-USD cost.
4. **Human reference verification:** Complete human verification of references (setting `checked: true` + reviewer code) on the generated pack and on 15–20 separately cleared representative samples (including real Voice Memos, hour-plus meetings, and Guam accents/names) by Jan 8, 2027.
5. **Disclosure & consent gate:** Review `PrivacyPage.tsx` ("OpenAI Whisper" wording) before switching even within OpenAI. Keep Deepgram and AssemblyAI isolated/blocked until revised disclosures, fresh provider-specific opt-in, and server-verifiable authorization are approved and shipped.
6. **Cutoff safety:** Even if no replacement qualifies by Feb 19, 2027, keep the deployed Feb 26, 2027 speech cutoff active so saved recordings remain recoverable without calling retired models.
