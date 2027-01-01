# Offline text route benchmark (`mtbench text`)

`mtbench text` compares text routes (current baseline, Luna, a stronger permitted
candidate, and explicitly unavailable routes) offline on identical checked text
excerpts, independent of speech transcription.

It lives in `internal/benchmark/textbench` and `cmd/mtbench/text.go`. Like the
speech benchmark in `docs/BENCHMARK.md`, it is isolated from the live server,
worker, database, and provider clients, has no network imports, and refuses live
manifests and `--allow-network`.

## Quick start with the synthetic Guam fixture pack

The ten-case fixture pack in `internal/benchmark/textbench/testdata/synthetic` contains
invented Guam technical meeting excerpts covering summaries, titles, item Q&A,
collection Q&A, decisions, conflicting owners/dates/figures, declared transcript
gaps, unsupported missing-evidence prompts, and a sealed held-out split. Both splits include all four tasks and a question about a gap in the recording. It is
not provider evidence and never produces a route recommendation.

```bash
D=internal/benchmark/textbench/testdata/synthetic
go run ./cmd/mtbench text verify --manifest $D/manifest.json --pin "$(cat $D/manifest.sha256)"
go run ./cmd/mtbench text run    --manifest $D/manifest.json --pin "$(cat $D/manifest.sha256)"
go run ./cmd/mtbench text show   --manifest $D/manifest.json --pin "$(cat $D/manifest.sha256)" \
  --candidate cand-stronger --case J1-SUM
# Held-out split (sealed by default):
go run ./cmd/mtbench text run --manifest $D/manifest.json --pin "$(cat $D/manifest.sha256)" \
  --split all --unseal-heldout --json /tmp/text-report.json
```

To regenerate the synthetic fixture pack, edit
`internal/benchmark/textbench/testdata/synthetic/gen.go` and run:

```bash
go run ./internal/benchmark/textbench/testdata/synthetic/gen.go
```

## Fail-closed guarantees

- **Comparable inputs:** Every case pins `source_sha256` and `reference_sha256`.
  Every recorded attempt output must also record `source_sha256` matching the
  case's pinned source digest, or it fails as `input_mismatch` and disqualifies
  the route. Held-out verification, scoring and inspection reject shared item IDs,
  identical meeting text and identical whole segments of six or more words across
  splits. The match is case and punctuation sensitive. Check partial overlaps and paraphrases manually.
- **Evidence scope** requires exactly one item for a summary, title or item
  question and at least two distinct items for a collection question.
  Titles belong only in title results. Only the answer can supply evidence for Q&A. Summary claims belong in
  the summary, key points, decisions and action items. An empty claim
  with a citation still fails screening.
- **Citations and abstention:** Material claims in summaries and Q&A must cite
  valid supplied evidence segment IDs. Broken IDs, uncited material claims,
  forbidden/superseded citations, leaked partial-status prefixes in titles,
  modified spoken words in `formatted_transcript`, and failing to abstain on a
  missing-evidence or gap prompt disqualify the route. Unjustified abstention on
  a supported case is tracked separately from provider failures and scores zero.
- **Screening vs. human review:** Automated lexical and citation screening can
  reject unsupported, mis-cited, or altered outputs, **but does not prove
  factuality on its own**. Every route must have passing human review records
  (`reviews/<candidate>/<case>.r<repeat>.json`) covering citation accuracy, factual
  accuracy, assignments/dates/figures, abstention appropriateness, and no
  invented facts. Missing or failed human reviews fail closed (`complete=false`)
  and exclude a route from the split ranking. Use `text show` to inspect each
  repeat and copy its `manifest_sha256`, `attempt_sha256`, `repeat` and
  `attempt` into the review, along with the reviewer and RFC 3339 review time.
  Changing the manifest or successful response requires a fresh review.
  Any critical omission also excludes the route. An abstention needs a reason
  and cannot include an answer or other material claims. Screening flags new
  figures in a reason, permitting numbers from the prompt, passages and gap
  times in minutes and seconds. Reviewers must check their meaning. An unfamiliar number alone requires inspection. A forbidden claim or failed human review disqualifies the route.
  If a refusal quotes a forbidden phrase, inspect its context in `text show`.
  Set `confirmed_denial` to true only when the reason denies every flagged
  claim. A generic pass leaves such a case unreviewed. Mark any invention
  as a failed review. Giving a reason alongside a non-abstaining answer
  disqualifies the response.
- **Retention and unavailable routes:** Each candidate records its
  `retention_check` (`zero_data_retention_required`,
  `zero_data_retention_verified`, `direct_fallback_policy`, `policy_ref`).
  OpenRouter requires verified zero data retention. Direct OpenAI also
  requires explicit direct policy verification. Unknown routes are ineligible. Unavailable routes are
  listed explicitly with their reason and never imputed.
- **JSON input** uses unique lowercase field names in each object. The
  replay rejects duplicate fields, including escaped duplicates and
  case variants, before interpreting prices, claims or review verdicts.
- **Attempt history:** Keep one JSON file per attempt in each candidate's
  case directory, named `r<repeat>-a<attempt>.json` starting at one.
  Only a failed attempt with matching input and no reported model mismatch
  permits another attempt. Gaps, attempts past the limit and attempts after
  a terminal result invalidate the run. All recorded costs and elapsed times
  still count. Only attempt files belong in these directories.
  Any other entry, including a temporary file or a name ending in `.JSON`,
  stops replay. Unplanned repeats also stop replay.
- **Model, latency, and cost integrity:** Unrecorded `actual_model` or
  `actual_version` marks a run `unverified_model`; a mismatch fails as
  `model_substituted`. Unknown cost (`cost_micro_usd: null`) or missing latency
  marks the candidate incomplete. The report keeps known charges as a lower
  bound and leaves the per-case price unset. Missing timings also make extra
  processing time a lower bound.
- **Abstention credit** requires a passing review. An otherwise valid refusal
  awaiting review counts as pending. A rejected refusal counts as missed.
  Neither receives credit for facts, citations or abstention.
- **No production recommendation without live evidence:** Synthetic runs always
  print `SYNTHETIC TEXT FIXTURES - not provider evidence; no production route recommendation`.
  Each ranking describes one split only. Offline replay cannot verify provider
  origin or authorization, even if the manifest labels a recording as live.
  The tool never recommends a production switch. Before any switch, verify
  authorized live evidence separately and require each candidate to pass every
  required task on both splits, including titles and gap abstention.

## Live trial

`mtbench text` never opens a connection. The separate `cmd/texttrial` command
sends generated sources through the app's own summary, answer and title code. It
compares the current models, GPT-6 Luna and GPT-6.1 Terra on OpenRouter and on
the direct OpenAI fallback.

```bash
# Rehearsal (default): sends nothing, prints the calls and expected cost.
go run ./cmd/texttrial

# Live: spends money. Needs the owner's approval first.
mkdir -p benchmark-private
( set -a; . "$HOME/.text-trial.env"; set +a
  exec go run ./cmd/texttrial -live -cap-usd 2 -out benchmark-private/text-trial-1 )
```

**Keys:** keep them out of the command line, where shell history and the process
list would record them. Create a private file outside the repository, then add
the two values in an editor:

```bash
( umask 077; touch "$HOME/.text-trial.env" )
# TEXT_TRIAL_OPENROUTER_API_KEY=...
# TEXT_TRIAL_OPENAI_API_KEY=...
```

The parentheses in the live command keep the keys out of your own shell. Delete
the file after the trial.

- **Cases:** a cited meeting summary with the recording prompt and with the
  video prompt, a title, an item answer, a collection answer, a question the
  recording cannot answer, a 90-minute transcript and a PDF question. Each
  candidate answers each case three times. No other source text can be sent.
- **Cap:** before each HTTP request, including retries, the command sets aside
  the most it could cost. If that would pass the cap, the request is not sent and
  the run stops. Each request asks for the standard price tier, and OpenRouter
  also gets a maximum price. The full amount stays counted unless the provider
  reports complete usage, or refuses the request for its key, credit, route or
  rate limit. **The cap covers one run.** A second run can spend it again.
- **Refusals:** the command rejects caps above $5, an output directory that
  exists, a model without a listed price and any OpenRouter request without zero
  data retention. It ignores the app's own variables.
- **Result:** `PASSED` needs every planned Luna answer on both routes to pass its
  checks, and every other model to have answered. `FAILED` means Luna gave a bad
  answer. `INCOMPLETE` means answers are missing, a route was left out, fewer
  than three repeats ran or the run stopped early. Only `PASSED` exits cleanly.
- **Review:** automatic checks cannot prove an answer is right. A person must
  read `review.md`, which shows each answer with the passages it cites, the
  expected facts and how the model finished.
- Run it before 2027-01-13 00:00 UTC. After that the current models are refused
  and there is nothing to compare against.

## Keeping real results private

Real excerpts, recorded live outputs, human review sheets, and JSON reports
belong in a private local directory outside source control (`benchmark-private/`
is gitignored). `mtbench text run --json` writes via a private `0600` temporary
file and atomic rename.

## Targeted verification

```bash
go test -race -count=1 ./internal/benchmark/textbench ./internal/benchmark ./cmd/mtbench
go vet ./internal/benchmark/textbench ./internal/benchmark ./cmd/mtbench
```
