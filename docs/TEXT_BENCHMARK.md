# Offline text route benchmark (`mtbench text`)

`mtbench text` compares text routes (current baseline, Luna, a stronger permitted
candidate, and explicitly unavailable routes) offline on identical checked text
excerpts, independent of speech transcription.

It lives in `internal/benchmark/textbench` and `cmd/mtbench/text.go`. Like the
speech benchmark in `docs/BENCHMARK.md`, it is isolated from the live server,
worker, database, and provider clients, has no network imports, and refuses live
manifests and `--allow-network`.

## Quick start with the synthetic Guam fixture pack

The fixture pack in `internal/benchmark/textbench/testdata/synthetic` contains
invented Guam technical meeting excerpts covering summaries, titles, item Q&A,
collection Q&A, decisions, conflicting owners/dates/figures, declared transcript
gaps, unsupported missing-evidence prompts, and a sealed held-out split. It is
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
  the route. Reusing a source excerpt across `dev` and `heldout` is refused.
- **Citations and abstention:** Material claims in summaries and Q&A must cite
  valid supplied evidence segment IDs. Broken IDs, uncited material claims,
  forbidden/superseded citations, leaked partial-status prefixes in titles,
  modified spoken words in `formatted_transcript`, and failing to abstain on a
  missing-evidence or gap prompt disqualify the route. Unjustified abstention on
  a supported case is tracked separately from provider failures and scores zero.
- **Screening vs. human review:** Automated lexical and citation screening can
  reject unsupported, mis-cited, or altered outputs, **but does not prove
  factuality on its own**. Every route must have passing human review records
  (`reviews/<candidate>/<case>.json`) covering citation accuracy, factual
  accuracy, assignments/dates/figures, abstention appropriateness, and no
  invented facts. Missing or failed human reviews fail closed (`complete=false`)
  and block any recommendation.
- **Retention and unavailable routes:** Each candidate records its
  `retention_check` (`zero_data_retention_required`,
  `zero_data_retention_verified`, `direct_fallback_policy`, `policy_ref`).
  Routes failing retention verification are ineligible. Unavailable routes are
  listed explicitly with their reason and never imputed.
- **Model, latency, and cost integrity:** Unrecorded `actual_model` or
  `actual_version` marks a run `unverified_model`; a mismatch fails as
  `model_substituted`. Unknown cost (`cost_micro_usd: null`) or missing latency
  marks the candidate incomplete rather than imputing zero.
- **No production recommendation without live evidence:** Synthetic runs always
  print `SYNTHETIC TEXT FIXTURES - not provider evidence; no production route recommendation`.
  Even on a future local offline replay of authorized live runs (`evidence: "live"`,
  `mode: "offline"`), a route is only put forward for manual sign-off on the
  `heldout` split after all references are human-checked, retention checks pass,
  and all human reviews pass.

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
