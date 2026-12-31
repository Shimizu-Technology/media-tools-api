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

## Rehearsal

Use synthetic inputs, a fake clock and intercepted provider I/O. Exercise requests admitted immediately before each guard starts and dispatch them immediately after it starts. Include persisted and reclaimed jobs, explicit choices, default selections, a direct fallback, a captioned video and a captionless video, and formatting already in progress. Record both attempted model IDs and usage before and after. A permitted call made before the cutoff remains metered.

Use a legacy queue writer with the guarded consumer to check payload compatibility. For the reverse direction, verify that the rollout procedure removes the old consumer before the new writer takes traffic. Rehearse rollback to the guarded version across both dates. Check for zero retired calls after each cutoff, terminal visible reasons, saved results and one explicit retry after restoration. A pass requires zero eligible unguarded consumers.
