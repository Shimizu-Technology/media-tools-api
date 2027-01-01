# Provider credit pauses

Issue: [#155](https://github.com/Shimizu-Technology/media-tools-api/issues/155) (`p1.14`)

When an AI provider says its account is out of credits, Media Tools stops sending
it requests. After a cooldown, one real request finds out whether credits were
added. Nothing is ever sent just to test.

The rules live in `internal/services/providerguard`. The state lives in
`provider_credit_state`, one row per provider key, so every worker and server
instance agrees and a restart forgets nothing. The row identifies the key by the
start of its SHA-256. A new key has no row and starts active.

## States

| State | Requests | Leaves when |
| --- | --- | --- |
| `active` | All are sent | The provider refuses one for having no credits |
| `paused` | All are refused before anything is sent or charged | The cooldown ends and a real request arrives |
| `recovering` | That one request is sent, the rest are refused | It succeeds, fails, or its six-minute lease ends |

- **Cooldowns:** 5, 15, 30, then 60 minutes. Each refused test moves one step. A
  success starts over.
- **One test at a time:** a compare-and-swap on the row picks the request. Parts of
  the same job, such as chunks of one recording, wait for its result instead of
  being refused, so the first retry after a top-up can finish the recording.
- **A test that proves nothing:** a timeout, an outage or a cancellation keeps the
  account paused at the same step. The next request may test.
- **Requests already sent:** they finish and their results are saved. Their answers
  do not end a pause or lengthen it.
- **Just after a recovery:** OpenAI refused an occasional request for about four
  minutes after credits were added. For ten minutes, only the fourth OpenAI refusal
  in a row pauses the account again. Recordings retry a refused chunk meanwhile.
- **State cannot be read:** the request is sent. The same database holds job leases
  and usage, so a full outage stops work anyway. What is left is a fault in the
  guard, and that must not stop a funded account.

OpenAI and OpenRouter pause separately. Summaries, titles and chat use OpenAI while
OpenRouter is paused. Videos with captions need neither. Uploads are always saved.
OpenAI speech and the OpenAI text fallback share a key, so they pause together.

### What does not pause anyone

Rate limits, rejected input, model refusals, outages and a rejected key never start
a pause. Neither do OpenRouter's `403` budget errors, or two of its `402` answers
([docs](https://openrouter.ai/docs/api_reference/limits#in-flight-spending-budget)):

- `limit_source: openrouter_in_flight_budget`: other running requests hold the
  budget for a moment. It is treated as a rate limit: OpenAI answers if it can, and
  otherwise the job waits for `Retry-After` and tries again.
- `reason: weight_exceeds_budget`: one request costs more than a low balance allows.
  Only that request is refused.

A key that reached its own spending limit is paused, because every request with it
would fail. Other keys are not affected.

## For the owner

Both endpoints need the owner key. Neither sends anything to a provider.

```text
GET  /api/v1/ops/providers
POST /api/v1/ops/providers/{openai|openrouter}/resume
```

After adding credits, call `resume` and then retry one item. Resume only ends the
cooldown. The provider becomes active when that real request succeeds.

Server logs have one line per change, and hold no keys or account links:

```text
provider_credits event=paused provider=openai cooldown=5m0s next_test_at=2027-01-01T10:05:00Z
```

| Event | Meaning |
| --- | --- |
| `paused`, `test_started`, `test_inconclusive`, `recovered` | State changes |
| `refused_after_recovery` | A refusal inside the ten minutes, not yet a pause |
| `resumed_by_owner` | The owner ended a cooldown |
| `key_limit_low`, `key_check_failed` | Results of the OpenRouter key check |
| `state_unavailable`, `state_not_saved` | The guard could not use its table |

### OpenRouter key check

`GET https://openrouter.ai/api/v1/key` is free. Real requests trigger it at most
every 15 minutes. It reports the key's own spending limit, not the account's
credits, and a key without a limit gives no signal. It only fills in the status page
and the logs. It never starts or ends a pause.

## Deploying migration 063

- **Deploy:** the new instance creates the table at startup. Nothing existing
  changes and no jobs need draining.
- **Overlap:** old instances ignore the table and behave as before. They may send a
  few requests to a paused account until they stop.
- **Roll back:** an older build refuses to start on a newer schema, so Render's
  rollback button is not enough.
  1. In a checkout that has migration 063, set `DATABASE_URL` to that database and
     check that `SELECT version, dirty FROM schema_migrations` says `63` and `f`.
  2. Run `make migrate-down` **once**. A second run would undo migration 062, which
     holds usage records.
  3. Deploy the older build. Do not restart the new build first, because it would
     apply 063 again. Until the older build is live, the running one logs
     `state_unavailable` and keeps sending requests. Only pauses are lost.

  The older build also runs safely with the table still there. But do not get there
  by editing the version: the next build with 063 would then fail to start, because
  the table already exists.
