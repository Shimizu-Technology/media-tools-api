# Scheduled model retirement

The API uses UTC and stops affected routes one day before the published shutdown dates. A server that starts before a cutoff enforces it without a restart. API, background, and recovery processes need this guard regardless of the configured model.

| Guard starts (UTC) | OpenAI shutdown | Route |
| --- | --- | --- |
| 2026-10-22 00:00 | 2026-10-23 | GPT-4o May 2024 snapshot |
| 2027-01-13 00:00 | 2027-01-14 | GPT-4o, GPT-4o mini, GPT-4.1 and GPT-4.1 mini families. Remote transcript formatting also stops. |
| 2027-01-19 00:00 | 2027-01-20 | GPT-4o mini transcribe March 2025 snapshot |
| 2027-02-25 00:00 | 2027-02-26 | Whisper, GPT-4o transcribe, GPT-4o mini transcribe and GPT-4o transcribe diarize families |

[OpenAI API deprecations](https://developers.openai.com/api/docs/deprecations)

## Rollout and rollback

1. Record the guarded build revision as the rollback floor. Inventory every API replica, worker and process that can reclaim durable work, including paused replicas and rollback targets.
2. Stop admission to older replicas and drain or stop their consumers before sending traffic to the guarded release. Confirm old processes have exited and cannot claim leases again. A read-only old instance may serve reads only if it cannot start any API or worker dispatch path.
3. Start the guarded build and verify the running revision on all eligible replicas. Queued jobs from previous versions use the current policy when they dispatch. Expired leases can be reclaimed by the guarded build.
4. If a later build needs rollback, restore the guarded revision or a later revision with the same cutoff protections. If none can run, stop affected API admission and workers until a guarded build is available.
5. Restore features through separately approved routes. Leave failed work terminal and let owners explicitly retry against the current route. Verify the saved source, existing results and ownership before retrying.

Manual summaries reserve a usage slot atomically with the queue record. The guarded worker marks the slot spent before the first permitted attempt. Terminal failures before dispatch release the original month’s slot. An older worker cannot distinguish those two cases. Keep new API writes behind the rollout check in step 2. Usage recorded by earlier releases lacks a per-job link for manual summaries. Keep historical ledger entries intact and avoid a second charge when the legacy payload resumes.

## Switching the default text model

The code defaults are `openai/gpt-6-luna` on OpenRouter and `gpt-6-luna` on the direct OpenAI fallback. An environment variable always wins over a code default, so set all four:

| Variable | Used for | New value |
| --- | --- | --- |
| `OPENROUTER_MODEL` | Summaries | `openai/gpt-6-luna` |
| `OPENROUTER_CHAT_MODEL` | Item and collection answers | `openai/gpt-6-luna` |
| `OPENROUTER_TITLE_MODEL` | Automatic titles | `openai/gpt-6-luna` |
| `OPENAI_SUMMARY_FALLBACK_MODEL` | All of them when OpenRouter fails | `gpt-6-luna` |

Do not leave `OPENROUTER_MODEL` or `OPENAI_SUMMARY_FALLBACK_MODEL` blank. A blank value counts as no model.

1. Run the live trial in [TEXT_BENCHMARK.md](TEXT_BENCHMARK.md#live-trial) and get the switch approved.
2. Before deploying, set all four variables to the models in use now. Otherwise the deploy itself switches every route that relies on a code default.
3. Deploy the build that supports GPT-6 request settings. Nothing changes for users yet.
4. Set the four variables to the new values and restart every API and worker process. Finish before 2027-01-13 00:00 UTC.
5. With generated content, check one summary, one item answer, one collection answer and one automatic title. Saved results must name the new model.

**Rollback:** change the variables, not the build. An earlier build sends GPT-6 requests in a shape the direct OpenAI route may reject. Until the cutoff the previous models still work. After it, use `openai/gpt-6.1-terra` and `gpt-6.1-terra`, which this build also supports at about ten times Luna's price.

An explicit request for a retiring model keeps that model until the cutoff. After it, the request is refused with a message to choose another model, and it is never moved to the default.

## Switching to local paragraph layout

The new server consumes the same job type as the previous remote formatter.
A rolling deployment with both consumers active can still transmit transcript
text and charge usage. The release owner must enforce this order.

1. Record the release commit and an inventory of all API instances, workers
   and restart targets. Before merging, prevent automatic publication of new
   client disclosures until the backend check below passes. If web publication
   cannot be held, release the backend in a separate change first. Do not
   release the native updates ahead of the API.
2. Pause admission and drain processing using the approved maintenance
   procedure. Verify zero active uploads and jobs. Stop every consumer that
   can dispatch remote formatting, including recovery workers. Confirm in the
   hosting control plane that old deployments are inactive and cannot restart.
   An empty queue or a successful health check alone does not establish this.
3. Deploy the local-only build. Verify the running revision for each instance,
   then check `/api/v1/ready` directly and through the web proxy. Verify
   the formatting results against the rehearsal below. A successful new
   layout must have `formatting_model=local-deterministic` and
   `formatting_version=local-paragraphs-v1`. Historical rows keep their
   original metadata. Do not reprocess existing user recordings as a test.
4. Reopen admission only on verified consumers. Release the new disclosures
   and retry controls. Check a synthetic skipped item, pending state, raw
   transcript and explicit retry. Record the deployed revisions and results.
5. Set the local-only revision as the new rollback floor. If that build
   cannot serve traffic, keep admission and processing paused until a fixed
   local-only release is ready. Never restore the remote formatter or clear
   historical charges.

### Local layout rehearsal

Use an isolated PostgreSQL test database at schema 062, synthetic speech and
intercepted provider I/O. Seed an old priority-zero pending layout and a
cap-skipped item before starting the new worker. Keep the old consumer stopped.
Check that foreground work runs first, the pending layout completes locally
and the skipped item stays unchanged until explicit retry. Verify automatic,
manual, legacy and retried jobs preserve tokens at the monthly cap with zero
outgoing requests and unchanged usage. A metered summary must still be capped.
Verify failed layout leaves the original readable and that immediate retry
cannot lose its durable job. Repeat with prepared statements. Record the
test result separately from the production inventory and readiness checks.

## Rehearsal

Use synthetic inputs, a fake clock and intercepted provider I/O. Exercise requests admitted immediately before each guard starts and dispatch them immediately after it starts. Include persisted and reclaimed jobs, explicit choices, default selections, a direct fallback, a captioned video and a captionless video, and formatting already in progress. Record both attempted model IDs and usage before and after. A permitted call made before the cutoff remains metered.

Use a legacy queue writer with the guarded consumer to check payload compatibility. For the reverse direction, verify that the rollout procedure removes the old consumer before the new writer takes traffic. Rehearse rollback to the guarded version across both dates. Check for zero retired calls after each cutoff, terminal visible reasons, saved results and one explicit retry after restoration. A pass requires zero eligible unguarded consumers.
