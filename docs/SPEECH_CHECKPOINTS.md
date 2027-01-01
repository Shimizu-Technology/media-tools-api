# Speech results and resumable chunks

Long recordings are transcribed in chunks. Each finished chunk is saved in
`audio_chunk_checkpoints`, so a restart or retry pays only for what is missing.

## When a saved chunk is reused

A saved result is reused only when everything that produced it matches the
current attempt. Anything missing, unknown or different is transcribed again.
Redoing a chunk costs one request. Reusing the wrong one puts another model's
words or times into the transcript without anyone noticing.

`audio.Fingerprint` lists what has to match:

| Part | Value today |
| --- | --- |
| Source | SHA-256 of the original recording |
| Endpoint and model | `/v1/audio/transcriptions`, the configured model |
| Settings | language, SHA-256 of the prompt, temperature, response format |
| Alignment | `provider-segments` (the speech model times its own words) |
| Preprocessing | codec, bitrate, sample rate, channels, chunk seconds, overlap seconds |

The chunk's own SHA-256 must match too. If a provider reports that a different
model ran than the one requested, the result is used for that attempt but never
resumed.

## Storage and mixed versions

There is no migration. The existing `content_hash` column holds
`speech-v<version>:<fingerprint hash>:<chunk hash>`, and the full fingerprint is
in the existing `result` JSON, where it is checked again before reuse.

Older workers look rows up by the bare chunk hash. They cannot read our rows,
and we never read theirs, because an old row does not say which model or
settings produced it. After a deploy or a rollback, recordings that were in
progress redo their finished chunks once. Rows are deleted when the recording
completes, when a replacement is rejected, or with the recording.

Raise `fingerprintVersion` in `internal/services/audio/compatibility.go` when
`NormalizeResult` starts producing something different, or when the fingerprint
gains a field.

## What an adapter must return

Every answer goes through `audio.NormalizeResult`, for recordings and for
captionless videos:

- Times are seconds from the start of the audio that was sent.
  `ShiftSegments` moves them onto the source timeline once, after loading.
- A missing language, speaker or confidence value stays missing.
- Speaker labels are kept only if the provider returned them and they are
  anonymous, like `speaker_0` or `B`. Names are dropped. Labels restart with
  every request, so `speaker_scope` records which chunk a label came from.
  Speakers are not stored or shown yet.
- A chunk with no words is `silence`. A chunk whose words failed quality checks
  is `uncertain`. `omitted_ranges` and `coverage.missing_ranges` carry this as
  the optional `kind` field.
- `RemoveOverlap` handles chunks that share audio. It cuts right after words
  both chunks agree on, or in the middle of the shared audio when they disagree.
  Without word times it estimates them from each passage, so a route that uses
  overlap should request word times. Production chunks share no audio, so this
  changes nothing today.

## Before switching speech routes

Nothing here enables a route. The production request, model and destination are
unchanged. Before any switch, confirm that the deployed adapter matches what
p1.15 measured: the same model, settings, alignment method and version,
bitrate, sample rate, chunk size and overlap. The #156 pack currently declares
`preprocess: original`, while the worker sends 64 kbps mono MP3 in 60-second
chunks, so the two do not match yet. A route with its own alignment step also
needs its own `Alignment` value.
