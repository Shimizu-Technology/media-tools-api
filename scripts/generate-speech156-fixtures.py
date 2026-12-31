#!/usr/bin/env python3
"""Generate the offline matched synthetic speech fixture pack for issue #156.

Synthesizes local audio using macOS `say` and `ffmpeg`/`ffprobe` with zero
network access, zero provider calls, and zero private recordings. Outputs a
digest-pinned `mtbench` manifest, measured references, offline control outputs
(never fake provider results), and explicitly UNAVAILABLE live route stubs.

Keep generated audio outside Git (e.g. in the private work folder's
`evidence/speech156` directory). This script refuses to write inside a Git
working tree unless `--allow-in-repo` is explicitly passed.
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
from pathlib import Path
from typing import Any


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
    reason: str = "checked silence control"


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
            SilenceSpec(40.0, 72.0, "checked silence control 1"),
            SilenceSpec(120.0, 140.0, "checked silence control 2"),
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
            SilenceSpec(50.0, 85.0, "checked silence control"),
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
    # Group D: Noisy speech with Guam place names and checked inaudible span (50-55s)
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
    proc = subprocess.run(cmd, check=True, capture_output=True, text=True)
    return proc.stdout.strip()


def probe_duration(path: Path) -> float:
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


def check_tools() -> set[str]:
    for tool in ("say", "ffmpeg", "ffprobe"):
        if shutil.which(tool) is None:
            sys.exit(f"required local tool not found on PATH: {tool}")
    voices_out = run_cmd(["say", "-v", "?"])
    voices = set()
    for line in voices_out.splitlines():
        name = line.split("  ", 1)[0].strip()
        if name:
            voices.add(name)
    return voices


def resolve_voice(preferred: str, installed: set[str]) -> str:
    if preferred in installed:
        return preferred
    for fallback in ("Samantha", "Daniel", "Karen", "Fred", "Ralph"):
        if fallback in installed:
            return fallback
    return next(iter(sorted(installed)))


def round2(x: float) -> float:
    return round(x, 2)


def synthesize_turn_wav(text: str, voice: str, rate: int, workdir: Path, idx: int) -> tuple[Path, float]:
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
    return wav_path, probe_duration(wav_path)


def synthesize_inaudible_wav(duration_sec: float, workdir: Path, idx: int) -> Path:
    wav_path = workdir / f"inaudible_{idx}.wav"
    run_cmd(
        [
            "ffmpeg",
            "-y",
            "-v",
            "error",
            "-f",
            "lavfi",
            "-i",
            f"anoisesrc=color=pink:amplitude=0.18:sample_rate=16000:duration={duration_sec:.2f}",
            "-ac",
            "1",
            "-ar",
            "16000",
            "-c:a",
            "pcm_s16le",
            str(wav_path),
        ]
    )
    return wav_path


def build_sample_audio(
    spec: SampleSpec,
    out_audio: Path,
    installed_voices: set[str],
    workdir: Path,
) -> tuple[float, list[dict[str, Any]]]:
    """Synthesize composite audio and return (actual_duration_sec, measured_excerpts)."""
    clips: list[tuple[float, Path]] = []
    excerpts: list[dict[str, Any]] = []
    max_end = spec.min_duration

    for idx, turn in enumerate(spec.turns):
        if turn.inaudible:
            dur = 8.0
            clip_path = synthesize_inaudible_wav(dur, workdir, idx)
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

        voice = resolve_voice(turn.voice, installed_voices)
        clip_path, dur = synthesize_turn_wav(turn.text, voice, turn.rate, workdir, idx)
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
    # Build ffmpeg filter_complex: silent base bed (or pink noise bed) + delayed clips.
    cmd = ["ffmpeg", "-y", "-v", "error"]
    if spec.noise_level > 0:
        cmd += [
            "-f",
            "lavfi",
            "-i",
            f"anoisesrc=color=pink:amplitude={spec.noise_level}:sample_rate=16000:duration={total_dur:.2f}",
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
        filter_parts.append(f"[{i}:a]adelay={delay_ms}|{delay_ms},apad=whole_dur={total_dur:.2f}[{label}]")
        mix_inputs.append(f"[{label}]")

    # normalize=0 preserves exact amplitudes without ducking speech during silence/overlap.
    filter_parts.append(
        f"{''.join(mix_inputs)}amix=inputs={len(mix_inputs)}:duration=first:dropout_transition=0:normalize=0,"
        f"alimiter=limit=0.95[out]"
    )

    out_audio.parent.mkdir(parents=True, exist_ok=True)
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
    run_cmd(cmd)
    actual_dur = probe_duration(out_audio)
    # Clamp excerpt ends to actual container duration (AAC/MP3 framing can differ by ~20ms).
    for ex in excerpts:
        if ex["end"] > actual_dur:
            ex["end"] = round2(actual_dur)
    return actual_dur, excerpts


def word_times(ex: dict[str, Any]) -> list[dict[str, Any]]:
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
    per_min_micro: int,
    spec: SampleSpec,
    duration_sec: float,
    excerpts: list[dict[str, Any]],
) -> dict[str, Any]:
    """Build strictly labeled offline control outputs (NEVER real provider results)."""
    billable_mins = int(math.ceil(duration_sec / 60.0))
    cost = billable_mins * per_min_micro
    target_sec = speed_target(duration_sec)
    segments: list[dict[str, Any]] = []
    gaps: list[dict[str, Any]] = []

    if control_id == "control-exact":
        elapsed_ms = int(round(target_sec * 0.65 * 1000))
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
        # Models whisper-1 output shape: word timestamps present, no native diarization.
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
            seg_end = ex["end"]
            if spec.code == "D2" and i == len(excerpts) - 1:
                seg_end = round2(duration_sec + 5.0)  # broken citation past audio end
            segments.append({"start": ex["start"], "end": seg_end, "text": text})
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
        "cost_micro_usd": cost,
        "segments": segments,
        "gaps": gaps,
    }


def is_inside_repo(target: Path) -> bool:
    repo_root = Path(__file__).resolve().parent.parent
    cur = target.resolve()
    return cur == repo_root or repo_root in cur.parents


def main() -> int:
    parser = argparse.ArgumentParser(description="Generate offline matched speech fixture pack for #156.")
    parser.add_argument("--out", required=True, help="Output directory (must be outside Git unless --allow-in-repo).")
    parser.add_argument(
        "--allow-in-repo",
        action="store_true",
        help="Allow writing inside a Git working tree (use only for temporary test runs).",
    )
    parser.add_argument(
        "--mark-checked-as",
        default="",
        help=(
            "Optional reviewer code to set checked=true on generated references. "
            "Default is empty (checked=false), honestly marking human review as missing."
        ),
    )
    args = parser.parse_args()

    out_dir = Path(args.out).expanduser().resolve()
    if not args.allow_in_repo and is_inside_repo(out_dir):
        sys.exit(
            f"refusing to write generated audio inside the media-tools-api repository: {out_dir}\n"
            "Write to a private work folder outside this repository (e.g. .../evidence/speech156)."
        )

    installed_voices = check_tools()
    out_dir.mkdir(parents=True, exist_ok=True)
    for sub in ("samples", "references", "outputs"):
        sub_path = out_dir / sub
        if sub_path.exists():
            shutil.rmtree(sub_path)

    offline_controls = [
        {
            "id": "control-exact",
            "model": "offline-control-exact",
            "version": "2027-01-01-control",
            "per_min_micro": 4500,
            "speakers": True,
            "timestamps": True,
            "preprocess": "original",
            "steps": [{"name": "offline_control", "host": ""}],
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
                "offline preparation only; live baseline run requires trial approval before "
                "February 26, 2027 whisper-1 shutdown"
            ),
        },
        {
            "id": "openai-gpt-transcribe-local-align",
            "provider": "openai+local",
            "reason": (
                "offline preparation only; live continuity trial requires approval, live model-pin "
                "verification, and local forced-alignment runner integration"
            ),
        },
        {
            "id": "deepgram-nova-3",
            "provider": "deepgram",
            "reason": (
                "out of Jan 4-22 trial scope (config-round.md); requires new-provider disclosure, "
                "opt-in consent, and mip_opt_out=true ZDR verification"
            ),
        },
        {
            "id": "assemblyai-stt-3-7",
            "provider": "assemblyai",
            "reason": (
                "out of Jan 4-22 trial scope (config-round.md); pre-recorded async API lacks default "
                "zero data retention and requires new-provider disclosure and consent"
            ),
        },
    ]

    all_dest_ids = [c["id"] for c in offline_controls] + [u["id"] for u in unavailable_live_routes]
    manifest_samples: list[dict[str, Any]] = []

    with tempfile.TemporaryDirectory(prefix="speech156-gen-") as tmp:
        tmp_path = Path(tmp)
        for spec in SAMPLE_SPECS:
            sample_workdir = tmp_path / spec.code
            sample_workdir.mkdir(parents=True, exist_ok=True)
            rel_audio = Path("samples") / f"{spec.code.lower()}.{spec.audio_format}"
            abs_audio = out_dir / rel_audio

            duration_sec, measured_excerpts = build_sample_audio(spec, abs_audio, installed_voices, sample_workdir)
            audio_sha, audio_size = sha256_file(abs_audio)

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
                "checked": bool(args.mark_checked_as.strip()),
                "checked_by": args.mark_checked_as.strip(),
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
                    "destinations": all_dest_ids,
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
                out_path = out_dir / "outputs" / ctrl["id"] / spec.code / "r1-a1.json"
                write_json(out_path, attempt)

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
                "steps": [{"name": st["name"], "host": st["host"], "pricing": pricing_obj(ctrl["per_min_micro"])} for st in ctrl["steps"]],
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
        "revision": 1,
        "approval_ref": "issue-156-offline-prep-no-live-approval",
        "evidence": "synthetic",
        "mode": "offline",
        "expires_at": "2027-02-26T00:00:00Z",
        "seed": 20270101,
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

    print(f"generated {len(manifest_samples)} matched synthetic speech samples in {out_dir}")
    print(f"manifest sha256: {manifest_sha}")
    print(f"human reference checked: {bool(args.mark_checked_as.strip())}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
