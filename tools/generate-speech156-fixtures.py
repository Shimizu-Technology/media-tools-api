#!/usr/bin/env python3
"""Generate the offline matched synthetic speech fixture pack for issue #156.

Synthesizes local audio using macOS `say` and `ffmpeg`/`ffprobe` with zero
network access, zero provider calls, and zero private recordings. Outputs a
digest-pinned `mtbench` manifest, measured references, offline control outputs
(never real provider measurements), and explicitly UNAVAILABLE live route stubs.

Safety and honesty guarantees:
- Refuses preexisting paths, symlinks (including symlinked parents), and any
  path inside any Git checkout before creating or modifying any files.
- Never deletes caller paths and has no in-repo bypass flag.
- Always emits `checked: false, checked_by: ""` on generated references;
  estimated anchor timestamps are uniform linear interpolations over each
  turn's measured duration and must be human-reviewed separately on pinned
  actual audio.
- Approves only offline fixture control IDs in `sample.destinations`; real
  provider routes remain declared `unavailable`.
- Uses deterministic seeds for `ffmpeg` `anoisesrc` noise synthesis, while
  noting that exact audio bytes/SHA-256 digests can still vary across macOS
  versions, installed `say` voice revisions, and `ffmpeg`/codec builds.
  The manifest pin covers audio and references, not recorded attempt files.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import math
import os
import shutil
import subprocess
import sys
import tempfile
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Protocol


MANIFEST_SEED = 20270101
SIMULATED_ALIGNMENT_PER_MIN_MICRO = 500
SIMULATED_ALIGNMENT_MS = 500
VOICE_FALLBACKS = ("Samantha", "Daniel", "Karen", "Moira", "Tessa", "Alex", "Fred", "Ralph")
DARWIN_SYSTEM_ROOT_SYMLINKS = frozenset({Path("/tmp"), Path("/var"), Path("/etc")})


@dataclass
class TurnSpec:
    start: float
    speaker: str
    voice: str
    rate: int
    text: str
    inaudible: bool = False


@dataclass
class EntitySpec:
    text: str
    critical: bool
    aliases: list[str] = field(default_factory=list)


@dataclass
class SilenceSpec:
    start: float
    end: float
    reason: str = "silence control"


@dataclass
class SampleSpec:
    code: str
    group: str
    split: str
    audio_format: str  # m4a, wav, mp3
    min_duration: float
    speakers: int
    turns: list[TurnSpec]
    entities: list[EntitySpec]
    silence: list[SilenceSpec] = field(default_factory=list)
    figure_aliases: list[str] = field(default_factory=list)
    noise_level: float = 0.0  # 0.0 = clean, >0 = pink noise amplitude


# All text, names, figures, and scenarios below are 100% synthetic.
SAMPLE_SPECS: list[SampleSpec] = [
    # Group A: Short voice notes and technical dictation (20-35s)
    SampleSpec(
        code="A1",
        group="A",
        split="dev",
        audio_format="m4a",
        min_duration=24.0,
        speakers=1,
        turns=[
            TurnSpec(
                start=2.0,
                speaker="S1",
                voice="Samantha",
                rate=175,
                text=(
                    "Voice note for the Hagatna office renovation. "
                    "Confirm the 1,250 dollar deposit before March 14 and check the webhook retry queue in PostgreSQL."
                ),
            ),
        ],
        entities=[
            EntitySpec("Hagatna", False),
            EntitySpec("1,250", True),
            EntitySpec("March 14", True),
            EntitySpec("PostgreSQL", False),
        ],
    ),
    SampleSpec(
        code="A2",
        group="A",
        split="dev",
        audio_format="m4a",
        min_duration=26.0,
        speakers=1,
        turns=[
            TurnSpec(
                start=2.0,
                speaker="S1",
                voice="Daniel",
                rate=170,
                text=(
                    "Technical memo from Tamuning. The credit adjustment is minus 300 dollars for batch 10-20, "
                    "and the cutoff review finishes in twenty twenty seven."
                ),
            ),
        ],
        entities=[
            EntitySpec("Tamuning", False),
            EntitySpec("minus 300", True, aliases=["-300"]),
            EntitySpec("10-20", True),
            EntitySpec("twenty twenty seven", True, aliases=["2027"]),
        ],
        figure_aliases=["-300", "2027"],
    ),
    SampleSpec(
        code="A3",
        group="A",
        split="heldout",
        audio_format="m4a",
        min_duration=24.0,
        speakers=1,
        turns=[
            TurnSpec(
                start=2.0,
                speaker="S1",
                voice="Samantha",
                rate=175,
                text=(
                    "Held out dictation for the Dededo clinic rollout. "
                    "Approve the 4,800 dollar hardware order by April 9 and verify TLS certificate rotation."
                ),
            ),
        ],
        entities=[
            EntitySpec("Dededo", False),
            EntitySpec("4,800", True),
            EntitySpec("April 9", True),
            EntitySpec("TLS", False),
        ],
    ),
    # Group B: Longer single-speaker with silence controls and restarts (150-180s)
    SampleSpec(
        code="B1",
        group="B",
        split="dev",
        audio_format="wav",
        min_duration=180.0,
        speakers=1,
        turns=[
            TurnSpec(
                start=5.0,
                speaker="S1",
                voice="Samantha",
                rate=170,
                text=(
                    "Good morning everyone. This is the weekly infrastructure planning recording for the Tamuning and Yigo sites. "
                    "We have 42 volunteers scheduled for the Saturday deployment window."
                ),
            ),
            TurnSpec(
                start=88.0,
                speaker="S1",
                voice="Samantha",
                rate=170,
                text=(
                    "Restarting after the quiet pause. The total equipment allocation is 48,750 dollars "
                    "and Elena owns the fiber splice checklist for Barrigada."
                ),
            ),
            TurnSpec(
                start=152.0,
                speaker="S1",
                voice="Samantha",
                rate=170,
                text=(
                    "Closing summary before we wrap. Submit final status notes by May 19 "
                    "so the morning audit starts on time."
                ),
            ),
        ],
        entities=[
            EntitySpec("Tamuning", False),
            EntitySpec("Yigo", False),
            EntitySpec("42", True),
            EntitySpec("48,750", True),
            EntitySpec("Elena", False),
            EntitySpec("Barrigada", False),
            EntitySpec("May 19", True),
        ],
        silence=[
            SilenceSpec(40.0, 72.0, "silence control 1"),
            SilenceSpec(120.0, 140.0, "silence control 2"),
        ],
    ),
    SampleSpec(
        code="B2",
        group="B",
        split="heldout",
        audio_format="wav",
        min_duration=150.0,
        speakers=1,
        turns=[
            TurnSpec(
                start=5.0,
                speaker="S1",
                voice="Daniel",
                rate=170,
                text=(
                    "Starting the Mangilao depot inventory briefing. "
                    "The backup generator maintenance quote came back at 19,200 dollars."
                ),
            ),
            TurnSpec(
                start=122.0,
                speaker="S1",
                voice="Daniel",
                rate=170,
                text=(
                    "Final checkpoint after the break. Confirm fuel tank inspection on June 18 "
                    "with Marcus before closing the ticket."
                ),
            ),
        ],
        entities=[
            EntitySpec("Mangilao", False),
            EntitySpec("19,200", True),
            EntitySpec("June 18", True),
            EntitySpec("Marcus", False),
        ],
        silence=[
            SilenceSpec(50.0, 85.0, "silence control"),
        ],
    ),
    # Group C: Overlapping multi-speaker meetings with dates and assignments (65-75s)
    SampleSpec(
        code="C1",
        group="C",
        split="dev",
        audio_format="m4a",
        min_duration=75.0,
        speakers=2,
        turns=[
            TurnSpec(
                start=3.0,
                speaker="S1",
                voice="Samantha",
                rate=175,
                text="Let us review the Barrigada network upgrade. Carlos, can you own the switch staging plan?",
            ),
            TurnSpec(
                start=15.0,
                speaker="S2",
                voice="Daniel",
                rate=175,
                text="Yes, I will publish the staging checklist by May 22 after the lab test completes.",
            ),
            # Deliberate multi-speaker overlap: S2 enters while S1 is still speaking.
            TurnSpec(
                start=29.0,
                speaker="S1",
                voice="Samantha",
                rate=170,
                text="The second item is the 12,400 dollar fiber trenching invoice from the Dededo contractor.",
            ),
            TurnSpec(
                start=32.5,
                speaker="S2",
                voice="Daniel",
                rate=180,
                text="Confirmed, finance approved that exact amount yesterday afternoon.",
            ),
            TurnSpec(
                start=50.0,
                speaker="S2",
                voice="Daniel",
                rate=175,
                text="Action items are the switch checklist on May 22 and the 12,400 dollar invoice sign off.",
            ),
        ],
        entities=[
            EntitySpec("Barrigada", False),
            EntitySpec("Carlos", False),
            EntitySpec("May 22", True),
            EntitySpec("12,400", True),
            EntitySpec("Dededo", False),
        ],
    ),
    SampleSpec(
        code="C2",
        group="C",
        split="heldout",
        audio_format="m4a",
        min_duration=65.0,
        speakers=2,
        turns=[
            TurnSpec(
                start=3.0,
                speaker="S1",
                voice="Samantha",
                rate=175,
                text="Quick sync on the Tumon hospitality kiosk release. Nadia owns the compliance checklist.",
            ),
            # Deliberate multi-speaker overlap.
            TurnSpec(
                start=18.0,
                speaker="S1",
                voice="Samantha",
                rate=170,
                text="We budgeted 7,650 dollars for the replacement tablet mounts this quarter.",
            ),
            TurnSpec(
                start=21.0,
                speaker="S2",
                voice="Daniel",
                rate=180,
                text="Understood, I will lock the vendor order before August 11.",
            ),
            TurnSpec(
                start=42.0,
                speaker="S2",
                voice="Daniel",
                rate=175,
                text="Final confirmation: compliance review and the 7,650 dollar mount order close on August 11.",
            ),
        ],
        entities=[
            EntitySpec("Tumon", False),
            EntitySpec("Nadia", False),
            EntitySpec("7,650", True),
            EntitySpec("August 11", True),
        ],
    ),
    # Group D: Noisy speech with Guam place names and marked inaudible span (50-55s)
    SampleSpec(
        code="D1",
        group="D",
        split="dev",
        audio_format="mp3",
        min_duration=55.0,
        speakers=1,
        turns=[
            TurnSpec(
                start=4.0,
                speaker="S1",
                voice="Samantha",
                rate=175,
                text="Field check near Hagatna Bay. The morning delivery brought 6 crates worth 890 dollars.",
            ),
            TurnSpec(
                start=24.0,
                speaker="S1",
                voice="Samantha",
                rate=175,
                text="",
                inaudible=True,
            ),
            TurnSpec(
                start=36.0,
                speaker="S1",
                voice="Samantha",
                rate=175,
                text="Moving south toward Inarajan. We need 12 backup batteries before the Saturday storm watch.",
            ),
        ],
        entities=[
            EntitySpec("Hagatna", False),
            EntitySpec("6", True),
            EntitySpec("890", True),
            EntitySpec("Inarajan", False),
            EntitySpec("12", True),
            EntitySpec("Saturday", True),
        ],
        noise_level=0.025,
    ),
    SampleSpec(
        code="D2",
        group="D",
        split="heldout",
        audio_format="mp3",
        min_duration=50.0,
        speakers=1,
        turns=[
            TurnSpec(
                start=4.0,
                speaker="S1",
                voice="Karen",
                rate=175,
                text="Outdoor note from Agat Marina. The sensor enclosure invoice totaled 2,150 dollars.",
            ),
            TurnSpec(
                start=21.0,
                speaker="S1",
                voice="Karen",
                rate=175,
                text="",
                inaudible=True,
            ),
            TurnSpec(
                start=32.0,
                speaker="S1",
                voice="Karen",
                rate=175,
                text="Heading down to Merizo pier to inspect all 15 tide gauges before sunset.",
            ),
        ],
        entities=[
            EntitySpec("Agat", False),
            EntitySpec("2,150", True),
            EntitySpec("Merizo", False),
            EntitySpec("15", True),
        ],
        noise_level=0.025,
    ),
]


def derive_noise_seed(sample_code: str, tag: str) -> int:
    """Return a deterministic uint32 seed for ffmpeg anoisesrc."""
    digest = hashlib.sha256(f"{MANIFEST_SEED}:{sample_code}:{tag}".encode("utf-8")).hexdigest()
    return int(digest[:8], 16)


def sha256_file(path: Path) -> tuple[str, int]:
    h = hashlib.sha256()
    size = 0
    with path.open("rb") as f:
        while chunk := f.read(65536):
            h.update(chunk)
            size += len(chunk)
    return h.hexdigest(), size


def write_json(path: Path, data: Any) -> bytes:
    path.parent.mkdir(parents=True, exist_ok=True)
    raw = (json.dumps(data, indent=2) + "\n").encode("utf-8")
    path.write_bytes(raw)
    return raw


def run_cmd(cmd: list[str]) -> str:
    try:
        proc = subprocess.run(cmd, check=True, capture_output=True, text=True)
    except subprocess.CalledProcessError as exc:
        # The argument list can include the entire spoken passage.
        detail = (exc.stderr or "").strip() or "no diagnostic on stderr"
        raise RuntimeError(f"{cmd[0]} exited with status {exc.returncode}: {detail}") from exc
    return proc.stdout.strip()


def round2(x: float) -> float:
    return round(x, 2)


def _is_allowed_system_symlink(path: Path) -> bool:
    if sys.platform != "darwin" or path not in DARWIN_SYSTEM_ROOT_SYMLINKS:
        return False
    try:
        return os.readlink(path).startswith("private/")
    except OSError:
        return False


def validate_output_dir(raw_out: str | Path) -> Path:
    """Validate that the target output path is a brand-new, non-symlink, non-Git directory.

    Rejects:
    - preexisting files, directories, or symlinks (including broken symlinks)
    - any symlink in the path or its ancestors (except macOS root /tmp, /var, /etc)
    - any path inside any Git checkout (detected via `.git` file or directory in
      any ancestor) or inside this repository.
    """
    raw = Path(raw_out).expanduser()
    anchored = raw if raw.is_absolute() else Path.cwd() / raw

    # Check each component before a later ".." can hide it. Collapse ".."
    # as we go so a missing directory cannot mask a subsequent symlink.
    cur = Path(anchored.anchor)
    for part in anchored.parts[1:]:
        cur = cur.parent if part == ".." else cur / part
        if cur.is_symlink() and not _is_allowed_system_symlink(cur):
            raise ValueError(f"refusing symlink in output path: {cur}")

    normalized = Path(os.path.normpath(str(anchored)))
    if os.path.lexists(normalized):
        raise ValueError(
            f"refusing preexisting output path (require a brand new directory): {normalized}"
        )

    resolved = normalized.resolve(strict=False)
    if os.path.lexists(resolved):
        raise ValueError(
            f"refusing preexisting output path (require a brand new directory): {resolved}"
        )

    repo_root = Path(__file__).resolve().parent.parent
    if resolved == repo_root or repo_root in resolved.parents:
        raise ValueError(f"refusing output path inside this repository: {resolved}")

    for candidate in (normalized, resolved):
        for ancestor in (candidate, *candidate.parents):
            if os.path.lexists(ancestor / ".git"):
                raise ValueError(
                    f"refusing output path inside a Git checkout ({ancestor}): {normalized}"
                )

    return normalized


def resolve_sample_voices(spec: SampleSpec, installed: set[str]) -> dict[str, str]:
    """Assign voices per speaker, enforcing distinct voices for multi-speaker samples."""
    if not installed:
        raise ValueError("no local speech synthesis voices installed")

    preferred_by_speaker: dict[str, str] = {}
    for turn in spec.turns:
        if turn.inaudible:
            continue
        preferred_by_speaker.setdefault(turn.speaker, turn.voice)

    assigned: dict[str, str] = {}
    used_voices: set[str] = set()
    ordered_installed = sorted(installed)

    for speaker, preferred in preferred_by_speaker.items():
        chosen = ""
        if preferred in installed and preferred not in used_voices:
            chosen = preferred
        else:
            for candidate in (*VOICE_FALLBACKS, *ordered_installed):
                if candidate in installed and candidate not in used_voices:
                    chosen = candidate
                    break
        if not chosen:
            raise ValueError(
                f"sample {spec.code}: cannot assign distinct voice for speaker {speaker}; "
                f"installed voices={sorted(installed)}"
            )
        assigned[speaker] = chosen
        used_voices.add(chosen)

    if spec.speakers > 1 and len(set(assigned.values())) < spec.speakers:
        raise ValueError(
            f"sample {spec.code}: requires {spec.speakers} distinct voices, "
            f"got {len(set(assigned.values()))} ({assigned})"
        )
    return assigned


def validate_measured_excerpts(
    spec: SampleSpec,
    excerpts: list[dict[str, Any]],
    speaker_voices: dict[str, str],
) -> None:
    """Validate acoustic/structural invariants on measured excerpt timings."""
    audible = [ex for ex in excerpts if not ex["inaudible"]]

    if spec.speakers > 1:
        used_speakers = {ex["speaker"] for ex in audible}
        used_voices = {speaker_voices[spk] for spk in used_speakers if spk in speaker_voices}
        if len(used_voices) < spec.speakers:
            raise ValueError(
                f"sample {spec.code}: expected at least {spec.speakers} distinct voices, got {used_voices}"
            )
        max_overlap = 0.0
        for i in range(len(audible)):
            for j in range(i + 1, len(audible)):
                if audible[i]["speaker"] == audible[j]["speaker"]:
                    continue
                overlap = min(audible[i]["end"], audible[j]["end"]) - max(
                    audible[i]["start"], audible[j]["start"]
                )
                if overlap > max_overlap:
                    max_overlap = overlap
        if max_overlap <= 0.0:
            raise ValueError(
                f"sample {spec.code}: multi-speaker sample has no measured cross-speaker overlap"
            )

    for sil in spec.silence:
        for ex in audible:
            if ex["start"] < sil.end and ex["end"] > sil.start:
                raise ValueError(
                    f"sample {spec.code}: speech excerpt [{ex['start']}, {ex['end']}] "
                    f"intersects silence control [{sil.start}, {sil.end}]"
                )


def build_inaudible_ffmpeg_cmd(duration_sec: float, seed: int, wav_path: Path) -> list[str]:
    return [
        "ffmpeg",
        "-y",
        "-v",
        "error",
        "-f",
        "lavfi",
        "-i",
        f"anoisesrc=color=pink:amplitude=0.18:sample_rate=16000:duration={duration_sec:.2f}:seed={seed}",
        "-ac",
        "1",
        "-ar",
        "16000",
        "-c:a",
        "pcm_s16le",
        str(wav_path),
    ]


def build_mix_ffmpeg_cmd(
    spec: SampleSpec,
    clips: list[tuple[float, Path]],
    total_dur: float,
    out_audio: Path,
) -> list[str]:
    cmd = ["ffmpeg", "-y", "-v", "error"]
    if spec.noise_level > 0:
        bg_seed = derive_noise_seed(spec.code, "background")
        cmd += [
            "-f",
            "lavfi",
            "-i",
            (
                f"anoisesrc=color=pink:amplitude={spec.noise_level}:"
                f"sample_rate=16000:duration={total_dur:.2f}:seed={bg_seed}"
            ),
        ]
    else:
        cmd += [
            "-f",
            "lavfi",
            "-i",
            f"anullsrc=r=16000:cl=mono:d={total_dur:.2f}",
        ]

    for _, clip_path in clips:
        cmd += ["-i", str(clip_path)]

    filter_parts: list[str] = ["[0:a]anull[base]"]
    mix_inputs = ["[base]"]
    for i, (start_sec, _) in enumerate(clips, start=1):
        delay_ms = int(round(start_sec * 1000))
        label = f"c{i}"
        filter_parts.append(
            f"[{i}:a]adelay={delay_ms}|{delay_ms},apad=whole_dur={total_dur:.2f}[{label}]"
        )
        mix_inputs.append(f"[{label}]")

    # normalize=0 preserves exact amplitudes without ducking speech during silence/overlap.
    filter_parts.append(
        f"{''.join(mix_inputs)}amix=inputs={len(mix_inputs)}:duration=first:dropout_transition=0:normalize=0,"
        f"alimiter=limit=0.95[out]"
    )

    cmd += ["-filter_complex", ";".join(filter_parts), "-map", "[out]", "-ac", "1", "-ar", "16000"]
    if spec.audio_format == "wav":
        cmd += ["-c:a", "pcm_s16le"]
    elif spec.audio_format == "m4a":
        cmd += ["-c:a", "aac", "-b:a", "64k"]
    elif spec.audio_format == "mp3":
        cmd += ["-c:a", "libmp3lame", "-b:a", "64k"]
    else:
        raise ValueError(f"unsupported audio_format: {spec.audio_format}")

    cmd.append(str(out_audio))
    return cmd


class AudioSynthesizer(Protocol):
    def installed_voices(self) -> set[str]: ...

    def synthesize_turn(
        self, text: str, voice: str, rate: int, workdir: Path, idx: int
    ) -> tuple[Path, float]: ...

    def synthesize_inaudible(
        self, sample_code: str, duration_sec: float, workdir: Path, idx: int
    ) -> Path: ...

    def mix_sample(
        self,
        spec: SampleSpec,
        clips: list[tuple[float, Path]],
        total_dur: float,
        out_audio: Path,
    ) -> float: ...


class MacOSAudioSynthesizer:
    """Default local audio synthesizer using macOS `say` + `ffmpeg`/`ffprobe`."""

    def installed_voices(self) -> set[str]:
        for tool in ("say", "ffmpeg", "ffprobe"):
            if shutil.which(tool) is None:
                raise RuntimeError(f"required local tool not found on PATH: {tool}")
        voices_out = run_cmd(["say", "-v", "?"])
        voices = set()
        for line in voices_out.splitlines():
            name = line.split("  ", 1)[0].strip()
            if name:
                voices.add(name)
        return voices

    def _probe_duration(self, path: Path) -> float:
        out = run_cmd(
            [
                "ffprobe",
                "-v",
                "error",
                "-show_entries",
                "format=duration",
                "-of",
                "default=noprint_wrappers=1:nokey=1",
                str(path),
            ]
        )
        return round(float(out), 3)

    def synthesize_turn(
        self, text: str, voice: str, rate: int, workdir: Path, idx: int
    ) -> tuple[Path, float]:
        aiff_path = workdir / f"turn_{idx}.aiff"
        wav_path = workdir / f"turn_{idx}.wav"
        run_cmd(["say", "-v", voice, "-r", str(rate), "-o", str(aiff_path), text])
        run_cmd(
            [
                "ffmpeg",
                "-y",
                "-v",
                "error",
                "-i",
                str(aiff_path),
                "-ac",
                "1",
                "-ar",
                "16000",
                "-c:a",
                "pcm_s16le",
                str(wav_path),
            ]
        )
        return wav_path, self._probe_duration(wav_path)

    def synthesize_inaudible(
        self, sample_code: str, duration_sec: float, workdir: Path, idx: int
    ) -> Path:
        wav_path = workdir / f"inaudible_{idx}.wav"
        seed = derive_noise_seed(sample_code, f"inaudible-{idx}")
        run_cmd(build_inaudible_ffmpeg_cmd(duration_sec, seed, wav_path))
        return wav_path

    def mix_sample(
        self,
        spec: SampleSpec,
        clips: list[tuple[float, Path]],
        total_dur: float,
        out_audio: Path,
    ) -> float:
        out_audio.parent.mkdir(parents=True, exist_ok=True)
        run_cmd(build_mix_ffmpeg_cmd(spec, clips, total_dur, out_audio))
        return self._probe_duration(out_audio)


def build_sample_audio(
    spec: SampleSpec,
    out_audio: Path,
    installed_voices: set[str],
    workdir: Path,
    synth: AudioSynthesizer,
) -> tuple[float, list[dict[str, Any]], dict[str, str]]:
    """Synthesize composite audio and return (actual_duration_sec, measured_excerpts, speaker_voices)."""
    speaker_voices = resolve_sample_voices(spec, installed_voices)
    clips: list[tuple[float, Path]] = []
    excerpts: list[dict[str, Any]] = []
    max_end = spec.min_duration

    for idx, turn in enumerate(spec.turns):
        if turn.inaudible:
            dur = 8.0
            clip_path = synth.synthesize_inaudible(spec.code, dur, workdir, idx)
            clips.append((turn.start, clip_path))
            end = round2(turn.start + dur)
            excerpts.append(
                {
                    "start": round2(turn.start),
                    "end": end,
                    "text": "",
                    "speaker": turn.speaker,
                    "inaudible": True,
                }
            )
            max_end = max(max_end, end + 2.0)
            continue

        voice = speaker_voices[turn.speaker]
        clip_path, dur = synth.synthesize_turn(turn.text, voice, turn.rate, workdir, idx)
        clips.append((turn.start, clip_path))
        end = round2(turn.start + dur)
        excerpts.append(
            {
                "start": round2(turn.start),
                "end": end,
                "text": turn.text,
                "speaker": turn.speaker,
                "inaudible": False,
            }
        )
        max_end = max(max_end, end + 2.0)

    total_dur = round2(max_end)
    actual_dur = synth.mix_sample(spec, clips, total_dur, out_audio)
    # Clamp excerpt ends to actual container duration (AAC/MP3 framing can differ by ~20ms).
    for ex in excerpts:
        if ex["end"] > actual_dur:
            ex["end"] = round2(actual_dur)

    validate_measured_excerpts(spec, excerpts, speaker_voices)
    return actual_dur, excerpts, speaker_voices


def word_times(ex: dict[str, Any]) -> list[dict[str, Any]]:
    """Uniform linear word-time estimates across a turn's measured span.

    These are estimates for offline control fixtures only — never verified
    word-level alignments. Human review must check anchors on pinned audio.
    """
    toks = ex["text"].split()
    if not toks:
        return []
    step = (ex["end"] - ex["start"]) / len(toks)
    out = []
    for i, tok in enumerate(toks):
        s = ex["start"] + i * step
        out.append({"w": tok, "start": round2(s), "end": round2(s + step)})
    return out


def speed_target(duration_sec: float) -> float:
    pts = [(1.0, 10.0), (10.0, 30.0), (30.0, 60.0), (60.0, 120.0), (120.0, 240.0)]
    mins = duration_sec / 60.0
    if mins <= pts[0][0]:
        return pts[0][1]
    for i in range(1, len(pts)):
        if mins <= pts[i][0]:
            frac = (mins - pts[i - 1][0]) / (pts[i][0] - pts[i - 1][0])
            return pts[i - 1][1] + frac * (pts[i][1] - pts[i - 1][1])
    return pts[-1][1]


def build_control_attempt(
    control_id: str,
    model: str,
    version: str,
    fabricated_per_min_micro: int,
    spec: SampleSpec,
    duration_sec: float,
    excerpts: list[dict[str, Any]],
) -> dict[str, Any]:
    """Build strictly labeled offline control outputs (NEVER provider measurements).

    Both `elapsed_ms` and `cost_micro_usd` below are fabricated offline test
    values used only to exercise `mtbench` scoring and disqualification checks.
    """
    billable_mins = int(math.ceil(duration_sec / 60.0))
    fabricated_cost = billable_mins * fabricated_per_min_micro
    target_sec = speed_target(duration_sec)
    segments: list[dict[str, Any]] = []
    gaps: list[dict[str, Any]] = []

    if control_id == "control-exact":
        # Use the reference timestamps as the simulated alignment output.
        elapsed_ms = int(round(target_sec * 0.65 * 1000)) + SIMULATED_ALIGNMENT_MS
        fabricated_cost += billable_mins * SIMULATED_ALIGNMENT_PER_MIN_MICRO
        for ex in excerpts:
            if ex["inaudible"]:
                gaps.append({"start": ex["start"], "end": ex["end"], "reason": "inaudible noise control"})
                continue
            segments.append(
                {
                    "start": ex["start"],
                    "end": ex["end"],
                    "text": ex["text"],
                    "speaker": {"S1": "spk_0", "S2": "spk_1"}.get(ex["speaker"], "spk_0"),
                    "words": word_times(ex),
                }
            )
    elif control_id == "control-whisper-shape":
        # Models whisper-1 capability shape: word timestamps present, no native diarization.
        elapsed_ms = int(round(target_sec * 0.75 * 1000))
        for ex in excerpts:
            if ex["inaudible"]:
                gaps.append({"start": ex["start"], "end": ex["end"], "reason": "inaudible noise control"})
                continue
            segments.append(
                {
                    "start": ex["start"],
                    "end": ex["end"],
                    "text": ex["text"],
                    "words": word_times(ex),
                }
            )
    elif control_id == "control-gpt-no-align":
        # Models gpt-transcribe WITHOUT local forced alignment: no word timestamps,
        # coarse full-span timing, and no native speaker labels.
        elapsed_ms = int(round(target_sec * 0.55 * 1000))
        audible = [ex for ex in excerpts if not ex["inaudible"]]
        for ex in excerpts:
            if ex["inaudible"]:
                gaps.append({"start": ex["start"], "end": ex["end"], "reason": "inaudible noise control"})
        if audible:
            joined = " ".join(ex["text"] for ex in audible)
            segments.append(
                {
                    "start": audible[0]["start"],
                    "end": audible[-1]["end"],
                    "text": joined,
                }
            )
    elif control_id == "control-disq-checks":
        # Negative control proving mtbench catches fabricated amounts, hidden omissions,
        # silence hallucinations, and broken out-of-range citations.
        elapsed_ms = int(round(target_sec * 0.50 * 1000))
        for i, ex in enumerate(excerpts):
            if ex["inaudible"]:
                # Intentionally omit gap declaration and hallucinate inside inaudible span on D1.
                if spec.code == "D1":
                    segments.append(
                        {
                            "start": ex["start"] + 1.0,
                            "end": ex["end"] - 1.0,
                            "text": "invented speech inside inaudible noise",
                        }
                    )
                else:
                    gaps.append({"start": ex["start"], "end": ex["end"], "reason": "inaudible noise control"})
                continue
            # Hidden interior omission on B1 middle excerpt.
            if spec.code == "B1" and i == 1:
                continue
            text = ex["text"]
            if spec.code == "A1":
                text = text.replace("1,250", "1,999")
            elif spec.code == "A2":
                text = text.replace("Tamuning", "Dededo")
            seg_end = ex["end"]
            if spec.code == "D2" and i == len(excerpts) - 1:
                seg_end = round2(duration_sec + 5.0)  # broken citation past audio end
            segments.append({"start": ex["start"], "end": seg_end, "text": text})
            if spec.code == "A2" and i == 0:
                # Mimic two overlapping chunks emitting the same turn.
                segments.append(segments[-1].copy())
        if spec.code == "B2" and spec.silence:
            s0 = spec.silence[0]
            segments.append(
                {
                    "start": round2(s0.start + 5.0),
                    "end": round2(s0.start + 9.0),
                    "text": "hallucinated thank you during silence",
                }
            )
            segments.sort(key=lambda s: s["start"])
    else:
        raise ValueError(f"unknown control_id: {control_id}")

    return {
        "status": "completed",
        "actual_model": model,
        "actual_version": version,
        "elapsed_ms": elapsed_ms,
        "cost_micro_usd": fabricated_cost,
        "segments": segments,
        "gaps": gaps,
    }


def generate_pack(
    out_path: str | Path,
    *,
    synth: AudioSynthesizer | None = None,
    specs: list[SampleSpec] | None = None,
) -> dict[str, Any]:
    """Generate the offline matched fixture pack into a brand-new output directory."""
    out_dir = validate_output_dir(out_path)
    active_synth = synth if synth is not None else MacOSAudioSynthesizer()
    active_specs = specs if specs is not None else SAMPLE_SPECS

    installed_voices = active_synth.installed_voices()
    # Pre-check voice availability before creating the output directory.
    for spec in active_specs:
        resolve_sample_voices(spec, installed_voices)

    # Fabricated synthetic control rates (micro-USD/min) for offline mtbench
    # scoring checks only — NOT provider quotes or live measurements.
    offline_controls = [
        {
            "id": "control-exact",
            "model": "offline-control-exact",
            "version": "2027-01-01-control",
            "per_min_micro": 4500,
            "speakers": True,
            "timestamps": True,
            "preprocess": "original",
            "steps": [
                {"name": "offline_control_transcribe", "host": ""},
                {"name": "simulated_alignment", "host": "", "per_min_micro": SIMULATED_ALIGNMENT_PER_MIN_MICRO},
            ],
        },
        {
            "id": "control-whisper-shape",
            "model": "offline-control-whisper-shape",
            "version": "2027-01-01-control",
            "per_min_micro": 6000,
            "speakers": False,
            "timestamps": True,
            "preprocess": "original",
            "steps": [{"name": "offline_control_transcribe", "host": ""}],
        },
        {
            "id": "control-gpt-no-align",
            "model": "offline-control-gpt-no-align",
            "version": "2027-01-01-control",
            "per_min_micro": 4500,
            "speakers": False,
            "timestamps": False,
            "preprocess": "original",
            "steps": [{"name": "offline_control_transcribe", "host": ""}],
        },
        {
            "id": "control-disq-checks",
            "model": "offline-control-disqualification",
            "version": "2027-01-01-control",
            "per_min_micro": 3500,
            "speakers": False,
            "timestamps": True,
            "preprocess": "original",
            "steps": [{"name": "offline_control_negative", "host": ""}],
        },
    ]

    unavailable_live_routes = [
        {
            "id": "openai-whisper-1",
            "provider": "openai",
            "reason": (
                "offline preparation only; live baseline requires verified account data controls, "
                "separate trial credentials, and pre-dispatch validation before February 26, 2027 shutdown"
            ),
        },
        {
            "id": "openai-gpt-transcribe-local-align",
            "provider": "openai+local",
            "reason": (
                "offline preparation only; local forced alignment has not run and live trial requires "
                "verified account data controls, separate trial credentials, and live model-pin validation"
            ),
        },
        {
            "id": "deepgram-nova-3",
            "provider": "deepgram",
            "reason": (
                "out of current trial scope; new third-party provider destination requires separate "
                "disclosure, provider-specific consent, and official terms verification"
            ),
        },
        {
            "id": "assemblyai-stt-3-7",
            "provider": "assemblyai",
            "reason": (
                "out of current trial scope; new third-party provider destination requires separate "
                "disclosure, provider-specific consent, and official terms verification"
            ),
        },
    ]

    # Approve ONLY offline fixture control IDs in sample.destinations.
    # Real provider routes remain declared unavailable and are never pre-approved here.
    offline_dest_ids = [c["id"] for c in offline_controls]
    manifest_samples: list[dict[str, Any]] = []

    out_dir.mkdir(mode=0o700, parents=True, exist_ok=False)

    # Keep intermediate audio inside the private pack even when TMPDIR
    # points into a checkout or the process is interrupted before cleanup.
    with tempfile.TemporaryDirectory(dir=out_dir, prefix="speech156-gen-") as tmp:
        tmp_path = Path(tmp)
        for spec in active_specs:
            sample_workdir = tmp_path / spec.code
            sample_workdir.mkdir(parents=True, exist_ok=True)
            rel_audio = Path("samples") / f"{spec.code.lower()}.{spec.audio_format}"
            abs_audio = out_dir / rel_audio

            duration_sec, measured_excerpts, _ = build_sample_audio(
                spec, abs_audio, installed_voices, sample_workdir, active_synth
            )
            audio_sha, audio_size = sha256_file(abs_audio)

            # Estimated midpoint anchors from uniform turn interpolation; must be
            # human-verified on pinned audio before setting checked=true.
            anchors: list[dict[str, Any]] = []
            for ex in measured_excerpts:
                if ex["inaudible"]:
                    continue
                ws = word_times(ex)
                if ws:
                    mid = ws[len(ws) // 2]
                    anchors.append({"word": mid["w"].strip(",.?!;:\"'"), "time": mid["start"]})

            ref_obj: dict[str, Any] = {
                "sample": spec.code,
                "checked": False,
                "checked_by": "",
                "duration_sec": duration_sec,
                "speakers": spec.speakers,
                "excerpts": measured_excerpts,
                "entities": [
                    {
                        "text": e.text,
                        **({"aliases": e.aliases} if e.aliases else {}),
                        "critical": e.critical,
                    }
                    for e in spec.entities
                ],
                "silence": [{"start": s.start, "end": s.end, "reason": s.reason} for s in spec.silence],
                "anchors": anchors,
            }
            if spec.figure_aliases:
                ref_obj["figure_aliases"] = spec.figure_aliases

            rel_ref = Path("references") / f"{spec.code.lower()}.json"
            ref_raw = write_json(out_dir / rel_ref, ref_obj)
            ref_sha = hashlib.sha256(ref_raw).hexdigest()

            manifest_samples.append(
                {
                    "code": spec.code,
                    "group": spec.group,
                    "split": spec.split,
                    "path": rel_audio.as_posix(),
                    "sha256": audio_sha,
                    "size_bytes": audio_size,
                    "duration_sec": duration_sec,
                    "language": "en",
                    "format": spec.audio_format,
                    "approved": True,
                    "destinations": offline_dest_ids,
                    "reference": rel_ref.as_posix(),
                    "reference_sha256": ref_sha,
                }
            )

            for ctrl in offline_controls:
                attempt = build_control_attempt(
                    ctrl["id"],
                    ctrl["model"],
                    ctrl["version"],
                    ctrl["per_min_micro"],
                    spec,
                    duration_sec,
                    measured_excerpts,
                )
                run_dir = out_dir / "outputs" / ctrl["id"] / spec.code
                attempt_number = 1
                if ctrl["id"] == "control-exact" and spec.code == "A2":
                    # A known, billed transcription failure that never reached
                    # alignment. Only the successful retry pays for both steps.
                    write_json(run_dir / "r1-a1.json", {
                        "status": "failed",
                        "error_category": "simulated_transcription_failure",
                        "actual_model": ctrl["model"],
                        "actual_version": ctrl["version"],
                        "elapsed_ms": 1250,
                        "cost_micro_usd": math.ceil(duration_sec / 60.0) * ctrl["per_min_micro"],
                    })
                    attempt_number = 2
                write_json(run_dir / f"r1-a{attempt_number}.json", attempt)

    def pricing_obj(per_min: int) -> dict[str, int]:
        return {
            "per_audio_minute_micro_usd": per_min,
            "per_request_micro_usd": 0,
            "per_mb_egress_micro_usd": 0,
            "per_mb_storage_micro_usd": 0,
        }

    manifest_candidates: list[dict[str, Any]] = []
    for ctrl in offline_controls:
        manifest_candidates.append(
            {
                "id": ctrl["id"],
                "kind": "speech",
                "adapter": "fixture",
                "provider": "synthetic-offline-control",
                "model": ctrl["model"],
                "version": ctrl["version"],
                "preprocess": ctrl["preprocess"],
                "capabilities": {"speakers": ctrl["speakers"], "timestamps": ctrl["timestamps"]},
                "steps": [
                    {
                        "name": st["name"],
                        "host": st["host"],
                        "pricing": pricing_obj(st.get("per_min_micro", ctrl["per_min_micro"])),
                    }
                    for st in ctrl["steps"]
                ],
                "outputs": f"outputs/{ctrl['id']}",
            }
        )
    for route in unavailable_live_routes:
        manifest_candidates.append(
            {
                "id": route["id"],
                "kind": "speech",
                "adapter": "unavailable",
                "provider": route["provider"],
                "model": "",
                "version": "",
                "capabilities": {"speakers": False, "timestamps": False},
                "steps": [],
                "outputs": "",
                "unavailable_reason": route["reason"],
            }
        )

    manifest = {
        "schema": 1,
        "trial_id": "speech156-offline-prep",
        "revision": 2,
        "approval_ref": "issue-156-offline-prep-no-live-approval",
        "evidence": "synthetic",
        "mode": "offline",
        # A replay window for new, zero-budget offline controls only. Never
        # extend an existing pin or tie CLI regression tests to a live model.
        "expires_at": (datetime.now(timezone.utc) + timedelta(days=30)).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "seed": MANIFEST_SEED,
        "repeats": 1,
        "max_attempts": 2,
        "budget": {"cap_micro_usd": 0, "currency": "USD", "lease_seconds": 0},
        "scoring": {
            "weights": {
                "words": 30,
                "names_numbers": 15,
                "reliability": 20,
                "speed": 15,
                "speakers": 10,
                "timing": 5,
                "cost": 5,
            },
            "tie_margin": 2,
            "timing_tolerance_sec": 2,
            "speed_targets": [
                {"minutes": 1, "seconds": 10},
                {"minutes": 10, "seconds": 30},
                {"minutes": 30, "seconds": 60},
                {"minutes": 60, "seconds": 120},
                {"minutes": 120, "seconds": 240},
            ],
        },
        "samples": manifest_samples,
        "candidates": manifest_candidates,
    }

    manifest_raw = write_json(out_dir / "manifest.json", manifest)
    manifest_sha = hashlib.sha256(manifest_raw).hexdigest()
    (out_dir / "manifest.sha256").write_text(manifest_sha + "\n", encoding="utf-8")

    return {
        "out_dir": out_dir,
        "sample_count": len(manifest_samples),
        "manifest_sha256": manifest_sha,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description=(
            "Generate the offline matched synthetic speech fixture pack for #156 "
            "into a brand-new private directory outside any Git checkout."
        )
    )
    parser.add_argument(
        "--out",
        required=True,
        help="Brand-new output directory outside any Git checkout (preexisting paths and symlinks are rejected).",
    )
    args = parser.parse_args(argv)

    try:
        result = generate_pack(args.out)
    except (ValueError, RuntimeError, FileExistsError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1

    print(f"generated {result['sample_count']} matched synthetic speech samples in {result['out_dir']}")
    print(f"manifest sha256: {result['manifest_sha256']}")
    print("human reference checked: False (estimated anchors require separate human review on pinned audio)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
