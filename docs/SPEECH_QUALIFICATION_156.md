# Speech Provider Qualification Preparation (Issue #156)

Refs #156. This document records the **Phase 1 continuity preparation and
offline qualification baseline** for replacing OpenAI `whisper-1` before its
scheduled **February 26, 2027** shutdown, and prepares **Phase 2 J1** live
comparisons.

> **Status:** Offline preparation and scoped documentation verification only.
> **No live provider calls, no paid spend, no private recordings, no human
> reference sign-offs, no candidate rankings, and no production route changes
> have been made.** The generated manifest permits only offline controls.
> It grants no authorization to send audio to providers.

---

## 1. Scoped OpenAI Routes & Out-of-Scope Candidates

All live provider routes below are currently **`UNAVAILABLE`** in the offline
qualification pack. Where a provider does not publish a static dated response
identifier, any future live run must capture and pin the actual returned model
identifier or flag the run `unverified_model`.

| Route ID | Current Status | Model / Retirement | Timestamps & Diarization | Notes & Verification Gates |
| --- | --- | --- | --- | --- |
| `openai-whisper-1` | **UNAVAILABLE** (proposed baseline, requires explicit trial authorization) | `whisper-1` — deprecated; scheduled shutdown **February 26, 2027** (alongside `gpt-4o-transcribe`, `gpt-4o-mini-transcribe` and `gpt-4o-transcribe-diarize`) | Supports native segment/word timestamps via `verbose_json` + `timestamp_granularities[]`; no native speaker diarization (must score `0` on multi-speaker attribution, never imputed). | Verify current OpenAI organization data-control settings for `/v1/audio/transcriptions` (no model training, no abuse-monitoring retention, no application-state retention) and official pricing before any live dispatch. |
| `openai-gpt-transcribe-local-align` | **UNAVAILABLE** (proposed continuity candidate, requires explicit trial authorization) | `gpt-transcribe` — OpenAI's documented file-transcription replacement (not on the Feb 26, 2027 shutdown list). Actual returned model ID must be recorded and pinned per live run. | `gpt-transcribe` returns text/JSON without `verbose_json` timestamps or diarization. Requires a separate **local forced-alignment** step for playback citations (and scores `0` on multi-speaker attribution unless a separate diarizer is evaluated). | **Local forced alignment has not run yet.** Speech step uses `/v1/audio/transcriptions` (same account-level data-control verification required); alignment runs locally with zero third-party transfer. Review existing app privacy wording naming "OpenAI Whisper" before any production cutover. |
| `deepgram-nova-3` | **UNAVAILABLE** (out of current trial scope) | Out of scope for Phase 1 continuity trial | Not evaluated offline or live | New third-party provider destination. Blocked pending separate official terms/pricing/retention verification, updated web/iOS/Android disclosures, fresh provider-specific opt-in, and server-verifiable authorization. |
| `assemblyai-stt-3-7` | **UNAVAILABLE** (out of current trial scope) | Out of scope for Phase 1 continuity trial | Not evaluated offline or live | New third-party provider destination. Blocked pending separate official terms/pricing/retention verification, updated web/iOS/Android disclosures, fresh provider-specific opt-in, and server-verifiable authorization. |

### Official OpenAI Documentation Sources

The retirement and timestamp claims were checked on January 1, 2027.
Recheck the current model guidance, endpoint terms, actual account settings
and pricing immediately before dispatch. Published defaults alone cannot
confirm the settings of the trial account.

- OpenAI Deprecations Calendar: <https://developers.openai.com/api/docs/deprecations>
- OpenAI Speech-to-Text Guide: <https://developers.openai.com/api/docs/guides/speech-to-text>
- OpenAI API Data Controls ("Your Data"): <https://developers.openai.com/api/docs/guides/your-data>
- OpenAI API Pricing: <https://openai.com/api/pricing/>

---

## 2. Local Forced Alignment Status

> **Update:** the server now has another way to time `gpt-transcribe`. It cuts
> recordings at pauses into pieces of up to 15 seconds and needs no alignment
> model ([details](SPEECH_CHECKPOINTS.md#times-for-gpt-transcribe)). That route
> is off by default and has not run against OpenAI. Forced alignment is only
> needed if the trial shows that these times are too coarse. The rest of this
> section describes that fallback.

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
  - Include alignment in the successful attempt's `elapsed_ms` and cost.
    Sum all attempts for total time and cost. `extra_processing_sec` measures
    time spent on earlier failed attempts when a retry succeeds.

---

## 3. Matched Generated-Fixture Pack (Offline)

The offline generator lives at
[`tools/generate-speech156-fixtures.py`](../tools/generate-speech156-fixtures.py)
with cross-platform stub-synthesis regression tests in
[`tools/test_generate_speech156_fixtures.py`](../tools/test_generate_speech156_fixtures.py).

Run `make test-speech-fixtures` to test the generator and CLI without
macOS voices. Both `make gate` and backend CI run this check.

The generator synthesizes local audio offline using macOS `say` + `ffmpeg`/`ffprobe` with
zero network calls and enforces strict path safety:
- Creates an owner-only directory outside Git. Intermediate audio stays
  inside it even if the system temporary directory points into a checkout.
- Rejects existing targets and symlinks, including parent links except
  macOS system aliases for /tmp, /var and /etc. It detects a Git checkout by
  an ancestor's `.git` file or directory. Keep output out of bare repositories
  and custom work trees that lack that marker.
- Never deletes caller paths (`shutil.rmtree` is not used) and has no in-repo
  bypass flag.

If generation fails, discard the incomplete output after inspecting it and
retry with a fresh path. Never reuse a partially generated directory.

### Sample Coverage (9 Matched Synthetic Samples)

These controls are at most three minutes long. They do not satisfy the
16-source comparison or the hour-plus recording requirement. Keep #156 open
for those cases, fresh blind references and separate empty, truncated,
fully silent and duplicate-boundary audio tests. The duplicated output
below tests scoring only.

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
- **Group D (Noisy speech with Guam place names & marked inaudible spans, `mp3`, 50–55s):**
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
  `ffmpeg`/codec builds. The manifest pin covers sample and reference
  digests. It **does not cover attempt JSON**. Keep a separate checksum
  inventory of the outputs alongside the original report and compare it
  before replay. A changed output can change a score under the same pin.
- **Replay window** — The CLI rejects a pack at its manifest's UTC
  `expires_at`. Revision 1 expires on February 26, 2027 at 00:00 UTC.
  New revision 2 synthetic packs last 30 days from generation. The revision
  describes the fixture design. Identify each pack by its pin. After expiry,
  generate a fresh pack with a new pin. This window applies only to offline
  controls and has no effect on provider cutoffs or authorization.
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
| `control-exact` | Exact words, simulated alignment, speakers, declared gaps and one billed retry on A2 | Eligible; high category scores, but remains `complete=false` and `ranking=none` while `checked=false` |
| `control-whisper-shape` | Exercises single-speaker-output capability shape (timestamps yes, diarization no) | Eligible; `speakers` explicitly marked unsupported and scored `0.0` |
| `control-gpt-no-align` | Exercises unaligned text-only output shape (no word timestamps, coarse span) | `timing` and `speakers` scored `0.0`; **DISQUALIFIED** on `B1`/`B2` (silence) and `D1`/`D2` (inaudible) because a coarse span straddles silence/inaudible windows |
| `control-disq-checks` | Negative control with fabricated amount (`A1`), place-name substitution and duplicated turn (`A2`), hidden omission (`B1`), inaudible speech (`D1`), silence hallucination (`B2`), and out-of-range citation (`D2`) | **DISQUALIFIED** on both `dev` and `heldout` splits |

The exact control simulates transcription at 4,500 micro-USD per started
minute and alignment at 500 micro-USD per started minute plus 500 ms per
successful run. On A2 the first transcription fails after 1.25 s. The retry
takes 6.5 s for speech and 0.5 s for alignment. The report must show 8.25 s,
9,500 micro-USD and two attempts, with four first-pass and five eventual
completions across the development split. The simulated alignment copies
estimated reference times. It cannot establish playback accuracy. The
report records attempt totals even though unchecked references prevent a
qualifying cost score or a ranking.

### Reproducing the Offline Pack and Verification Locally

Create the pack and inventory once. Keep the original inventory private.
For later replays set `OUT` to the saved directory and run only the second
block. Never rebuild the inventory from the files being checked.

```bash
OUT="$(mktemp -d)/speech156-pack" &&
  python3 tools/generate-speech156-fixtures.py --out "$OUT" &&
  (export LC_ALL=C && cd "$OUT" && shasum -a 256 outputs/*/*/*.json > attempts.sha256)
```

Run this block as a unit in Bash. Missing, changed or added attempt files
stop the replay before scoring.

```bash
(
  set -euo pipefail
  export LC_ALL=C
  (cd "${OUT:?Set OUT to the saved pack}" && shasum -a 256 outputs/*/*/*.json | diff -u attempts.sha256 -)
  PIN="$(cat "$OUT/manifest.sha256")"
  go run ./cmd/mtbench verify --manifest "$OUT/manifest.json" --pin "$PIN"
  go run ./cmd/mtbench run    --manifest "$OUT/manifest.json" --pin "$PIN"
  go run ./cmd/mtbench run    --manifest "$OUT/manifest.json" --pin "$PIN" --split all --unseal-heldout --json "$OUT/report.json"
  go run ./cmd/mtbench show   --manifest "$OUT/manifest.json" --pin "$PIN" --candidate control-exact --sample C1
)
```

---

## 4. Open Gates Before Any Live Trial (Phase 2 J1)

`cmd/speechtrial` runs the OpenAI comparison through the server's own code. It
implements item 2 below. Nothing has been sent with it. Step 1 uses the generated
pack: 9 recordings, 10.8 minutes, sent 3 times to each model. That costs about
$0.35 at list prices, and a few cents more if blank pieces need a wider request.
Those count toward the cap too. Once the owner has approved it:

```bash
OUT="$(mktemp -d)/speech156-pack"
python3 tools/generate-speech156-fixtures.py --out "$OUT"
# Now a person listens to $OUT/samples, corrects the times in $OUT/references/*.json,
# and sets "checked": true and "checked_by" in each file. plan pins the references
# and refuses changed words, names or numbers.
go run ./cmd/speechtrial plan --pack "$OUT" --approval-ref "<where it was approved>" --cap-usd 2
# The only step that costs money. It reads the key from OPENAI_TRIAL_API_KEY.
go run ./cmd/speechtrial run --pack "$OUT" --pin "<pin>" --balance-usd "<balance>" --allow-network
go run ./cmd/speechtrial report --pack "$OUT" --pin "<pin>"
```

- **Step 1 only:** `plan` and `run` refuse a cap above $2 and every recording that
  this repository did not generate. They prove it by generating all nine again and
  comparing the files and texts, so run them on the same Mac as the generator, from
  the top of the repository. That takes about a minute each time. After a macOS,
  voice or ffmpeg update, generate a new pack. Real recordings (step 2) need their
  own change to the code.
- **Cap:** before each request, the cost of the audio in exactly that request is
  reserved, in started minutes. Then its real length is charged at list prices,
  because OpenAI's answers give no price. A request without an answer keeps its
  full reservation. Step 1 has one spending record, always in
  `.media-tools-speech-trial` in the user's home directory, whatever the
  environment says. All plans share its $2, and the first `run` fixes the cap. The
  approval text is kept there as a note and changes nothing. The code cannot
  notice if someone restores an older copy of the record or moves the folder by
  hand, so don't.
- **Token usage:** OpenAI's [example answer][transcription-api] for
  `gpt-transcribe` reports usage in tokens, but its [price list][pricing] has only
  a price per minute for this model ($0.0045, both read on January 2, 2027). So
  token usage in an answer is normal, and the trial charges by the minute. Confirm
  the total in the OpenAI dashboard.
- **Another model:** if an answer names a model that we did not ask for, the run
  stops, and that request keeps its full reservation. The name is never printed or
  saved.
- **Key:** to use the app's own key from `OPENAI_API_KEY`, add `--use-app-key` to
  `run`. The dashboard total then includes the app's other usage and cannot
  confirm what the trial cost.
- **Recordings:** the plan pins the SHA-256 of each one. A recording with another
  hash, or one that is more than a second longer or shorter than the manifest
  says, is refused. ffmpeg opens only plain audio containers, never playlists.
- **Running again** sends only what has no completed answer for the same plan and
  recording. Everything sent before still counts against the cap.
- **Report:** it prints `NOT A PASS` and exits with an error when an answer is
  missing, a reference was not checked by a person, the plan does not match, or a
  model has no scored results. It also does when the scorer finds missing or
  invented speech, or a wrong critical name or number, in an answer of
  `gpt-transcribe`. For `whisper-1`, the baseline, it only prints them. The scores
  are printed either way. Otherwise compare its numbers with the agreed pass
  marks. It also shows the cost of retries. An answer without any model name is
  mentioned, but that alone is not a failure.
- **Errors** never repeat what OpenAI sent, apart from the status and error names
  on a fixed list. Redirects are refused.
- With piece-level times, perfect text scores about 86 of 100 for timing on the
  generated pack. Read the timing score against that.

[transcription-api]: https://developers.openai.com/api/reference/resources/audio/subresources/transcriptions/methods/create
[pricing]: https://developers.openai.com/api/docs/pricing

Any live trial requires separate authorization and a new manifest.
Limit initial trials to **generated fixtures only**. Before dispatch,
record the approved sources, each permitted destination and processing step,
and the authorized total paid cap and expiry. Verify the source owner's
permission for each transfer. Exclude any unapproved pairing. Check deletion
terms and the deletion procedure for inputs, intermediate files and outputs.
Never send source credentials or public links to originals.

Reserve the worst-case cost before each dispatch against one shared ledger
across concurrent runs. Include repeats, retries, failed requests, conversion,
alignment, optional features, storage and egress. Stop if cost or remaining
balance is unknown, a reservation would exceed the cap, or approval expires.
An unavailable model cannot be silently replaced. Record the returned model
and verify the pin before scoring.

1. **Account-level data controls:** Verify OpenAI organization settings for
   `/v1/audio/transcriptions` (no training, no abuse-monitoring retention, no
   application-state retention) and verify current official pricing before
   dispatch.
2. **Separate trial credentials & budget guard:** Provision separate trial API
   credentials. Use `Gate.Execute` to reserve and settle each attempt.
   The adapter must pass the callback context to the HTTP request and
   configure its client with `GuardedTransport` to enforce the permit.
   `Execute` alone does not configure the HTTP client.
3. **Local forced-alignment runner:** Implement and test the local forced
   alignment stage for `openai-gpt-transcribe-local-align`, measuring real
   wall-clock latency, memory, alignment accuracy, and word preservation.
4. **Human reference verification & fresh blind held-out set:** Human-review
   references and estimated anchor times on pinned actual audio (setting
   `checked: true` + reviewer code), and prepare separately cleared
   representative samples (including a sealed blind held-out split) before any
   production route recommendation.
5. **Disclosure, consent, and cutoff safety:** Review existing privacy copy
   before switching even within OpenAI. Keep third-party providers isolated
   until separate disclosure and consent approval ships. The [application
   cutoff](MODEL_RETIREMENT_ROLLOUT.md) starts **February 25, 2027 at
   00:00 UTC**, one day before the **February 26, 2027** provider shutdown.
   Keep the cutoff active even if no replacement qualifies.
