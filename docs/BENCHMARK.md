# Offline transcription benchmark (`mtbench`)

`mtbench` compares transcription candidates against human-checked reference
excerpts and keeps any future billable trial inside a hard, shared budget. It
lives in `cmd/mtbench` and `internal/benchmark`. It does not import the server,
worker, database or provider clients, and nothing in the live app imports it.

This build is offline only. It replays recorded outputs from disk, has no
provider adapters, and refuses live manifests and `--allow-network`. Provider
integrations will come in later tickets, and each will go through the gate
described below.

## Quick start with the synthetic fixture

The fixture in `internal/benchmark/testdata/synthetic` is invented: placeholder
media bytes, made-up sentences and three fake candidates. It is there to prove
that the tool works. It is not provider evidence.

```bash
D=internal/benchmark/testdata/synthetic
go run ./cmd/mtbench verify --manifest $D/manifest.json --pin "$(cat $D/manifest.sha256)"
go run ./cmd/mtbench run    --manifest $D/manifest.json --pin "$(cat $D/manifest.sha256)"
go run ./cmd/mtbench show   --manifest $D/manifest.json --pin "$(cat $D/manifest.sha256)" \
  --candidate cand-fast --sample C1
# Held-out split, only once finalists are fixed:
go run ./cmd/mtbench run --manifest $D/manifest.json --pin "$(cat $D/manifest.sha256)" \
  --split all --unseal-heldout --json /tmp/report.json
```

To change the fixture, edit `gen.go` and run
`go run ./internal/benchmark/testdata/synthetic/gen.go` from the repo root.

## What a run reports

The report covers each split separately. The default run scores only the dev
split; the held-out split needs `--unseal-heldout`. For each candidate it shows:

- the pinned model and version, and the model and version each run says it
  actually used. A run that records no model is flagged as unverifiable. A
  run that reports a different model or version fails as a substitution.
- first-pass completions apart from eventual completions, failed and
  ambiguous attempts counted by category, duplicate boundary counts, and runs
  that have no recorded output. Missing outputs are flagged and never filled in.
- median, p90 and max time to readable evidence. Each run adds the elapsed
  times of all attempts, and reports time lost to failures separately. Include
  backoff and queuing in recorded intervals so they cover the full wait.
  Missing timing stays unknown. Only fully measured candidates can set the
  cost baseline or appear in the ranking.
- total cost across all attempts, failed ones included, and cost per finished
  audio hour. If any attempt's cost is unknown, the candidate's cost is
  reported as unknown and is not estimated.
- category scores (words, names and numbers, reliability, speed, speakers,
  timing, cost), using the weights, tie margin, timing tolerance and speed
  targets declared in the manifest. Ranking forms deterministic tie groups
  relative to the highest remaining total (within the tie margin) and orders
  each group by secondary criteria: fewer critical mistakes, better timing,
  lower median wait, fewer steps, higher total, then candidate ID.
- disqualifications for unmarked gaps, broken citations, speech in checked
  silence or inaudible-only spans, or invented figures in reference speech.
  References may pin normalized aliases (`aliases` on an entity or
  `figure_aliases` on the reference) for spoken figures such as `"2027"` for
  `"twenty twenty seven"` so genuine normalized numbers are accepted while
  invented figures stay disqualified. Numbers outside the reviewed windows do
  not affect the score. Speaker attribution counts every active speaker in
  overlapping frames. An unsupported capability scores zero.
- routes declared `unavailable`, listed with their reason and no scores.

A synthetic manifest always says `SYNTHETIC FIXTURES - not provider evidence`
and never recommends a candidate. A live report recommends nothing outside the
held-out split, and even there it only names a leading complete candidate for
manual review.

`show` puts one checked sample next to one run's output: reference and
hypothesis words for each excerpt, where each anchor word landed, the recorded
model, cost and timing. It prints to the terminal and is never written to the
report.

## Checked speech and omissions

The reference loader rejects overlapping audible excerpts from the same
speaker, invalid silence ranges and anchors outside the source. Different
speakers may overlap. Merge nested spans from one speaker before scoring.
Keep silence controls separate from audible excerpts and use single-word
timing anchors so providers can be compared across alignment formats.
For an alignment entry with several words, the scorer estimates their
starts at equal intervals between the recorded start and end.

Numeric signs matter. The scorer treats a Unicode minus, hyphen, nonbreaking
hyphen, figure dash or en dash like an ASCII hyphen in signed numbers, dates
and ranges. For example, `10–20` matches `10-20` and differs from `1020`.
For spoken forms such as “minus 300”, pin `-300` as an approved entity alias.

A reviewer can list a shorter equivalent on a reference entity. If the
transcript uses that form in the checked excerpt, the word and coverage
scores accept each occurrence separately. The inspection keeps the verbatim
reference. One alias cannot replace multiple occurrences in an excerpt.
If the reference contains both “2027” and “twenty twenty seven”, the scorer
reserves one “2027” for the literal before using any extra matches to shorten
the spoken phrase. An isolated “2027” cannot cover both. An extra alias also
cannot shorten a phrase already present in the transcript. Each approved
short form has its own count. If some words are missing, inspect the original
excerpt because matching repeated figures in order can misplace an error.
A standalone
`figure_aliases` entry only exempts that figure from the invented-number check.

Each output word contributes once to WER/entity scoring when it falls inside
any audible checked excerpt, and each word can support at most one audible
reference excerpt for coverage. For simultaneous turns, a word matching
one speaker's reference cannot fill a turn that lacks that word. The scorer
prefers a matching full turn, then a phrase, then a token. Among simultaneous
speakers, the other words in a segment help identify who said a misheard
word. If none match, the closest start and end times can locate a misheard
interjection. Its word errors still count. If the same words could fill a
trimmed edge of another speaker's turn, the report marks the result incomplete
and excludes it from ranking. The same applies when tied timestamps could
explain a gap.

The scorer compares the sum of the start and end time differences for each
turn. It allows the same drift per boundary as the coverage check below.
A word shared by two speakers cannot prove who said it at a trimmed edge.
If the resulting ranges overlap for simultaneous speakers, timing alone
cannot assign the word. A direct word match still counts. Otherwise, all
tied turns keep that word for manual review only. An adjacent turn can also
qualify for review if its timing is at least as close within that allowance
or other words in the segment match it. Unassigned words earn no coverage.
The scorer tests each turn independently. If even all its plausible words
cannot explain a gap, the omission still disqualifies the candidate.
Inspect overlapping turns manually, especially with identical timing,
repeated phrases or missing speaker labels.

When complete word-level timestamps are present on a segment, words are
assigned to the checked windows they fall in. When word-level timestamps are
absent, a segment straddling consecutive checked windows allocates its tokens
across overlapping audible excerpts up to each excerpt's expected word count;
treat segment-only straddling as an approximation and review those spans by
hand when word timestamps are unavailable. Order the reference turns as spoken
and review simultaneous turns by hand because word error rate still depends on
their order.

Speech inside a silence control or an inaudible span with no active audible
speaker disqualifies the candidate. Complete word timestamps place each word
by its midpoint, including the start of the control and excluding its end.
With missing, partial or inconsistent timestamps, any positive overlap of a
speech segment with the control disqualifies the candidate. Check those
boundaries by hand before using the results. Staying silent or declaring a
gap with no words is valid.

The coverage score uses the actual union of speech and declared gaps inside
each excerpt. A short trim at either outer edge reduces measured coverage.
It does not by itself disqualify a run if the trim is within both the timing
tolerance and 10% of the excerpt length. An unmarked interior hole still
disqualifies the run.

A long timestamp can mask a nearly empty transcript. As a screening rule,
estimate the expected word count by multiplying the reference count by the
fraction of time outside declared gaps and rounding to the nearest word.
Count overlapping gaps once. Flag a hidden omission if at least two words
and at least half the expected words are missing. Cap represented time at
the declared duration plus the fraction of reference words returned times
the excerpt length. A single missing word still affects word error rate.
Inspect flagged excerpts against the recording before making any live
decision. Speech rates can vary within a window.

## Manifest rules (fail closed)

`LoadManifest` refuses the file unless its SHA-256 matches the reviewed
`--pin`. It also refuses unknown fields. Validation rejects:

- synthetic evidence in live mode, an expired approval, missing scoring
  weights, or weights that don't add up to 100;
- versions that can float (`""`, `latest`, `default`, ...);
- sample or reference paths that are absolute or point outside the manifest
  directory;
- a sample destination that isn't a declared candidate, and a group with dev
  samples but no held-out sample;
- live mode without a positive cap and a bounded reservation lease.

Each sample pins its checked reference file with `reference_sha256`. A checked
reference must include a reviewer code and excerpts. Reusing a source digest
across development and held-out data is refused. The operator still controls
which finalists run and when to unseal the held-out split.

Every selected sample is fingerprinted (SHA-256 and size) before anything is
scored, and `mtbench verify` also verifies every sample's pinned
`reference_sha256` and reference structure. An unapproved, missing or modified
sample or reference stops the whole run. A sample that isn't approved for a
given candidate is reported as `not_permitted` and makes that candidate
ineligible, because the comparison no longer uses matched inputs.

## Trial budget ledger

`internal/benchmark/ledger.go` is the durable budget for one approved trial.
It is an append-only JSONL journal in an operator-chosen private directory.
Each record is hash-chained to the previous one, and writes are serialized
across processes by an exclusive `flock`. Every call takes the lock, re-reads
and verifies the whole journal, makes its decision, appends, and fsyncs before
it returns. Nothing is cached between calls.

Ledger operations accept caller cancellation while waiting for a lock
and before committing a change. After dispatch, settlement has its own
bounded deadline so cancellation cannot erase a confirmed charge. A
confirmed cost takes precedence over a later refusal on the same permit.
Journal records must fit in 4 MiB including the newline. The ledger rejects
larger records before writing. If confirmed charges exceed the numeric
range, status returns an error and the trial stays frozen.

- **Cap and approval binding.** Both the cap and `approval_ref` are fixed when
  the trial opens. A new manifest revision with a different cap or a different
  `approval_ref` is refused, and a second `trial_id` in the same ledger
  directory cannot reuse the same `approval_ref` to reset the shared cap.
  Keep each approval claim and its journal together in that private directory.
  If the claim is damaged or its journal disappears, registration stops.
  Reconcile recorded spend before restoring the pair from a trusted backup.
  Moving trials to a fresh directory loses this protection.
- **Manifest revisions.** Revisions only move forward. A process still
  holding an older revision can't reserve, and reusing a revision number with
  different contents is refused. Spend counts across all revisions of the
  trial.
- **Reservations.** Before each attempt the caller reserves the worst case.
  For each step (speech, alignment, conversion) that covers audio minutes
  rounded up, requests, egress MB and storage MB. Any unknown price refuses
  the reservation.
- **Committed spend** is settled actuals plus the full reserved amount of
  everything outstanding, expired or ambiguous. A reservation is granted only
  if it fits in what remains.
- **Attempts.** Attempts are numbered in order. A retry needs the previous
  attempt to have settled. An outstanding, expired or ambiguous attempt
  blocks retries, because replay is never automatic.
- **Expiry and overruns.** Once its lease runs out (or it is marked ambiguous),
  a reservation can no longer be refunded or reduced: a lower actual cost is
  refused and the full reserved amount stays counted. If a confirmed actual
  cost comes back higher than the reservation—even after lease expiry or an
  ambiguous mark—the overrun is still recorded atomically and the trial freezes
  immediately so no remaining allowance can be spent.
- **Crashes.** The kernel drops a crashed process's lock, and its durable
  reservation stays counted. A torn final line (a crash in the middle of an
  append) makes the ledger refuse to work until `mtbench ledger recover`
  truncates that line and logs a recovery record. `Recover` validates that the
  trial was opened before truncating, so an only torn first line is never
  silently truncated. That truncation is safe: a reservation returns only after
  its line is complete and fsynced, so nothing could have been dispatched
  against a torn record. A broken hash chain is never repaired automatically.
- **Unavailable ledger.** A missing directory, an unwritable directory, a lock
  timeout or an unsupported platform refuses the operation.

```bash
go run ./cmd/mtbench ledger status  --dir <private-dir> --trial <trial-id>
go run ./cmd/mtbench ledger recover --dir <private-dir> --trial <trial-id> --reason "<why>"
```

Known limit: the hash chain detects edits and reordering. It can't detect
someone deleting whole trailing records, because that looks the same as
history that never happened. Keep the ledger directory private to the
operator account.

## Network gate

`Gate.Authorize` is the only route to the network. It checks, in this order:
live manifest and live evidence, the explicit network flag, approval expiry,
a non-fixture candidate, a pinned version, an approved step host, an approved
and fingerprinted sample, the sample's permitted destinations, a known worst
case cost, the current ledger position, a known balance at or above that cost,
and finally the ledger reservation. The provider lookup runs outside the lock.
Under the lock, the reservation check subtracts same-provider costs settled
since the lookup began (they may be missing from the balance) and
outstanding, expired and ambiguous reservations for that provider from the reported
account balance. A fresh lookup excludes earlier settlements. A balance source
must reflect confirmed costs at the start of each lookup or report unknown.
Failed balance checks never create a reservation.

`GuardedTransport` sends a request only with a valid, unused permit for that
exact HTTPS host on the default port. Immediately before dispatch it checks
the current trial revision, approval deadline, freeze status and outstanding
reservation under the ledger lock. A refused redirect or second request cannot
refund an earlier request that reached the transport. Anything else
is refused before a byte leaves the machine, and the error is marked
`ErrNotSent`.

`Gate.Execute` settles the reservation:

- a confirmed actual cost settles at that amount;
- a provable refusal before any network I/O settles at zero, and returning
  from the adapter closes the permit, including on failure or panic;
- a timeout, lost reply, panic or missing cost is marked ambiguous and stays
  counted at the full reservation.

## Keeping private artifacts private

The CLI writes JSON to a private temporary file in the destination directory
and renames it into place. Replacing an existing report keeps the new file
private. Choose a regular file as the destination.

Real samples, references, recorded outputs, reports and ledgers belong in a
private local directory outside this repository. `.gitignore` excludes
`benchmark-private/`, `*.ledger.jsonl` and `*.ledger.lock` as a backstop. A
manifest carries only non-identifying sample codes and fingerprints. Never
commit real transcripts, reference text or provider output.

## Tests

```bash
go test -race -count=1 ./internal/benchmark ./cmd/mtbench
```

The tests use fake clocks, fake balance sources, fake transports and helper
processes (re-runs of the test binary). They cover cross-process and goroutine
contention at the cap, a hard crash after a reservation, torn writes and
recovery, tampering, lease expiry, concurrent manifest revisions, ambiguous
failures, unauthorized samples, destinations and versions, unknown cost and
balance, disabled network, permit reuse, held-out sealing, repeatability and
each scoring rule. None of them open a socket or call a provider.
