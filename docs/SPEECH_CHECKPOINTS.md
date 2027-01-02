# Speech results and resumable chunks

Long recordings are transcribed in chunks. Each finished chunk is saved in
`audio_chunk_checkpoints`, so a restart or retry pays only for what is missing.

## When a chunk is saved

The database can be far from the server, about 90 ms for each round trip. With
pieces of a few seconds, that delay decides how fast a recording finishes.

- At the start of an attempt, one query reads all saved chunks that match.
- Each answer is saved with the job's progress in one SQL statement
  (`SaveAudioPieceWithLease`). That is one round trip and its own transaction.
  The job row is locked only while the database runs it, so parallel chunks and
  lease renewal do not wait for each other's network delay. Do not split it into
  several statements.
- The statement checks the lease after it has the lock, and the triggers check it
  again when a chunk is written. A worker that lost the job writes nothing.
- If someone is changing the item at that moment, for example its title, only the
  progress is skipped. The answer is paid for and does not wait.
- A worker sends its next chunk only after its last answer is saved. If another
  chunk fails or the credits run out, answers already on their way are still
  saved.

## When a saved chunk is reused

A saved result is reused only when everything that produced it matches the
current attempt. Anything missing, unknown or different is transcribed again.
Redoing a chunk costs one request. Reusing the wrong one puts another model's
words or times into the transcript without anyone noticing.

`audio.Fingerprint` lists what has to match:

| Part | Value today |
| --- | --- |
| Source | SHA-256 of the original recording |
| Endpoint and model | `/v1/audio/transcriptions`, the configured model, and the model names we accept in its answers |
| Settings | language, SHA-256 of the prompt, temperature, response format |
| Alignment | `provider-segments` (the speech model times its own words), or `pause-cuts-v1` for `gpt-transcribe` |
| Preprocessing | codec, bitrate, sample rate, channels, chunk seconds, overlap seconds |

The chunk's own SHA-256 must match too. A saved row must also read back exactly
as we would write it, so a field that is missing or `null` never counts as zero,
and a damaged result such as `{}` never counts as silence.

## Which model ran

A model name can be an alias that the provider points at a new version. So the
answer itself has to show which model ran, by a name on that route's accepted
list (`TranscriberOptions.AcceptedModels`). Names must match exactly.

| Route | Accepted names | What resumes |
| --- | --- | --- |
| `whisper-1`, today's route | no name, or `whisper-1` | both |
| `gpt-transcribe`, off by default | no name, or `gpt-transcribe` | both |
| Any other model, without a list | none | nothing; every retry starts over |
| Alias `x` that answers as `x-2026-12-01` | `x-2026-12-01` | only answers with that name |
| Pinned version whose answers name no model | no name (`""`) | answers with no name |

The two OpenAI models are the only exceptions to "the answer must show it".
OpenAI's answers on this route do not name a model, and requiring one would end
resuming. If OpenAI changed the model behind either name without saying so, we
would not notice.

Every name on a list must be the same model. List `""` only when the requested
model is itself a pinned version. Changing a list redoes the saved chunks of
recordings in progress. An answer from a model that is not accepted is used for
that attempt but not saved. With `gpt-transcribe`, an answer that names another
model fails the recording or video instead. It is not retried by itself, and the
user reads that an admin has to fix the setup. The setting is in code only, so
changing `OPENAI_TRANSCRIPTION_MODEL` alone gives a route that does not resume.
The server logs a warning at startup when that is the case.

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
gains a field. A new request field must be added to the fingerprint too.
`TestFingerprintCoversEveryRequestField` fails until it is.

## What an adapter must return

Every answer goes through `audio.NormalizeResult`, for recordings and for
captionless videos:

- A 200 answer needs a `text` field, or at least one segment or word with text
  in it. Anything else, such as `{}` or `{"status":"queued"}`, is an error and
  is not saved. For recordings the worker asks once more, within the same charge
  to the account. A second such answer fails the chunk like any other error.
- Times are seconds from the start of the audio that was sent.
  `ShiftSegments` moves them onto the source timeline once, after loading.
  For recordings, `CapSegments` then ends each citation no later than the
  recording, using the best length available. The source's own header is never
  used for this, because it can be wrong in either direction: raw `.aac` has
  only an estimate, and a VBR MP3 without a Xing header can report several
  times its real length.
  - A recording sent whole: the length measured on the MP3 we prepared, then
    the provider's `duration` if nothing was measured, then no cap.
  - A recording sent in chunks: each citation ends by its chunk's end, and by
    the measured length of the prepared MP3 when there is one.
- `duration` is optional. Without it, a chunk ends at its known length or at the
  end of the recording, whichever comes first.
- A missing language, speaker or confidence value stays missing.
- Speaker labels are kept only if the provider returned them and they are
  anonymous, like `speaker_0` or `B`. Names are dropped. Labels restart with
  every request, so `speaker_scope` records which chunk a label came from.
  Speakers are not stored or shown yet.
- A chunk that came back with an empty `text` is `silence`. A chunk whose words
  failed quality checks is `uncertain`. `omitted_ranges` and
  `coverage.missing_ranges` carry this as the optional `kind` field.
- `RemoveOverlap` handles chunks that share audio. It cuts right after words
  both chunks agree on, or in the middle of the shared audio when they disagree.
  A cut never splits a word the provider timed as a whole.
  Without word times it estimates them from each passage, so a route that uses
  overlap should request word times. Production chunks share no audio, so this
  changes nothing today.

## Times for `gpt-transcribe`

This model returns text without times. The server cuts the prepared MP3 into
pieces of 5 to 15 seconds, at the quietest moment in each range, and sends each
piece alone. The words then get the start and end of their piece
(`internal/services/audio/pieces.go`). We do not guess a time inside the piece,
so a citation can start up to 15 seconds before its words, or 22 for words that a
wider request found (see below).

- Each piece has its own checkpoint. The model and `pause-cuts-v1` are in the
  fingerprint, so pieces and `whisper-1` chunks are never joined. A recording in
  progress during a switch starts over with the new model. Its older chunks stay
  saved, and are used again if the switch is undone before it finishes.
- The model returns none of Whisper's confidence values. We use the loudness
  that we measured for the cuts instead. A piece is silent when no part of it is
  louder than -55 dBFS.

  | Answer | Silent piece | Piece with sound |
  | --- | --- | --- |
  | Blank | silence | one wider request if there are words next to it, otherwise a gap, however short |
  | Words | left out and reported as a gap | kept |

  An answer that leaves a gap is not saved as finished, so a retry asks about that
  piece again. A blank answer does not start a retry by itself. If another error
  does, each of the job's attempts (at most five) asks again, with at most one
  wider request per blank piece.

  Music or noise without words is therefore reported as a gap too. The checks
  for repeated text still apply to recordings.
- The model sometimes returns nothing for clear speech, and the same audio gives
  the same blank again. So when all pieces are done, `RecoverBlanks`
  (`internal/services/audio/blanks.go`) sends a blank piece once more with 5 to 7
  seconds of each neighbour, cut at the quietest moment.
  - Only a neighbour with at least three words is included. If neither has them,
    or the piece is over 20 dB quieter than they are, nothing is sent.
  - The last three words before the piece and the first three after it must each
    come back exactly once. Only the text between them is kept. Otherwise the gap
    stays. The neighbours' own words never change.
  - The words found get the times of everything that was sent, because we do not
    know where in it they are. That is at most 29 seconds, and it overlaps the
    citations next to it.
  - They are saved under the blank piece's own checkpoint, so a later attempt does
    not pay for them again. They never lead to another wider request in the same
    attempt.
  - Languages written without spaces have no separate words to compare, so their
    blank pieces stay gaps.
- Silence is reported only when a whole minute of the recording had no words, as
  with 60-second chunks. Ordinary pauses are not gaps.
- The pieces are WAV, because cutting an MP3 lost about 0.1 seconds at every cut.
  They upload about 2 MB a minute. They are written one at a time while ffmpeg
  waits, and deleted after use, so only the pieces in use are on disk.
- An hour of audio is about 360 requests, where `whisper-1` needs 60.
- If speech has no pause for 15 seconds, a cut can split a word between two
  pieces. No sound is lost.

### Videos without captions

- Videos have no field for gaps, so the transcript shows `[unclear audio]` there,
  also when no words came back at all. A video that is silent from start to end
  gets an empty transcript, as with `whisper-1`, unless words came back for it.
  Those are left out and leave the same note.
- Passages are joined into citations of up to 15 seconds for this model and 30
  for `whisper-1`. Repeated words stay, because speech does not repeat itself as
  rolling captions do.
- With `whisper-1`, the download and the speech share five minutes, as before.
  With `gpt-transcribe`, speech has its own limit of five minutes plus half the
  length of the audio, so 65 minutes for a two-hour video. The job
  has no limit of its own, because the worker renews its lease while it runs. So
  with `gpt-transcribe` the longest video is the one that downloads in five minutes.
  `whisper-1` gets the audio in one request of at most 25 MB, about 54 minutes.
- Finished pieces are not saved. A restart or a retry sends the whole video
  again.

Change `AlignmentPauseCuts` when the way we cut changes.

## Before switching speech routes

Nothing here enables a route. The production request, model and destination are
unchanged until `OPENAI_TRANSCRIPTION_MODEL` is set to `gpt-transcribe`. Before
any switch, confirm that the deployed adapter matches what
p1.15 measured: the same model, settings, alignment method and version,
bitrate, sample rate, chunk size and overlap. The #156 pack currently declares
`preprocess: original`, while the worker sends 64 kbps mono MP3 in 60-second
chunks, so the two do not match yet. A route with its own alignment step also
needs its own `Alignment` value. Set the route's accepted model names as well, or
its recordings will not resume.
