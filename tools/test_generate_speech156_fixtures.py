#!/usr/bin/env python3
"""Regression tests for tools/generate-speech156-fixtures.py.

Runs on both Linux and macOS using stub synthesis (no macOS `say` or `ffmpeg`
required) to verify path safety, sentinel preservation, manifest honesty,
timing and overlap constraints, and deterministic noise seeding.
"""

from __future__ import annotations

import ast
import contextlib
import hashlib
import importlib.util
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from typing import Any
from unittest.mock import patch


SCRIPT_PATH = Path(__file__).resolve().parent / "generate-speech156-fixtures.py"


def load_generator_module():
    spec = importlib.util.spec_from_file_location("generate_speech156_fixtures", SCRIPT_PATH)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod
    spec.loader.exec_module(mod)
    return mod


GEN = load_generator_module()


class StubSynthesizer:
    """Deterministic cross-platform stub synthesizer for regression tests."""

    def __init__(
        self,
        voices: set[str] | None = None,
        words_per_sec: float = 2.6,
        fixed_turn_dur: float | None = None,
    ) -> None:
        self._voices = set(voices) if voices is not None else {"Samantha", "Daniel", "Karen"}
        self._words_per_sec = words_per_sec
        self._fixed_turn_dur = fixed_turn_dur
        self.turn_calls: list[tuple[str, str, int]] = []
        self.inaudible_calls: list[tuple[str, float, int]] = []
        self.mix_calls: list[tuple[str, float]] = []

    def installed_voices(self) -> set[str]:
        return set(self._voices)

    def synthesize_turn(
        self, text: str, voice: str, rate: int, workdir: Path, idx: int
    ) -> tuple[Path, float]:
        self.turn_calls.append((voice, text, rate))
        if self._fixed_turn_dur is not None:
            dur = self._fixed_turn_dur
        else:
            word_count = max(1, len(text.split()))
            dur = round(word_count / self._words_per_sec, 3)
        wav = workdir / f"turn_{idx}.wav"
        wav.write_bytes(f"STUB-TURN:{voice}:{dur}:{text}\n".encode("utf-8"))
        return wav, dur

    def synthesize_inaudible(
        self, sample_code: str, duration_sec: float, workdir: Path, idx: int
    ) -> Path:
        self.inaudible_calls.append((sample_code, duration_sec, idx))
        wav = workdir / f"inaudible_{idx}.wav"
        wav.write_bytes(f"STUB-INAUDIBLE:{sample_code}:{duration_sec}\n".encode("utf-8"))
        return wav

    def mix_sample(
        self,
        spec: Any,
        clips: list[tuple[float, Path]],
        total_dur: float,
        out_audio: Path,
    ) -> float:
        self.mix_calls.append((spec.code, total_dur))
        out_audio.parent.mkdir(parents=True, exist_ok=True)
        payload = f"STUB-MIX:{spec.code}:{spec.audio_format}:{total_dur}:{len(clips)}\n".encode("utf-8")
        out_audio.write_bytes(payload)
        return total_dur


class TestSpeech156GeneratorSafety(unittest.TestCase):
    def test_no_rmtree_or_removed_flags_in_script(self) -> None:
        src = SCRIPT_PATH.read_text(encoding="utf-8")
        tree = ast.parse(src, filename=str(SCRIPT_PATH))
        for node in ast.walk(tree):
            if isinstance(node, ast.Attribute) and node.attr == "rmtree":
                self.fail("generator script must not reference rmtree")
            if isinstance(node, ast.Name) and node.id == "rmtree":
                self.fail("generator script must not reference rmtree")
        self.assertNotIn("--allow-in-repo", src)
        self.assertNotIn("--mark-checked-as", src)

    def test_failed_tool_reports_stderr_without_echoing_speech(self) -> None:
        command = ["say", "-v", "Samantha", "private text"]
        failure = subprocess.CalledProcessError(7, command, stderr="voice unavailable\n")
        err = io.StringIO()
        with patch.object(GEN, "generate_pack", side_effect=lambda _: GEN.run_cmd(command)), \
                patch.object(GEN.subprocess, "run", side_effect=failure), contextlib.redirect_stderr(err):
            self.assertEqual(GEN.main(["--out", "unused"]), 1)
        self.assertIn("say exited with status 7: voice unavailable", err.getvalue())
        self.assertNotIn("private text", err.getvalue())

    def test_cli_rejects_removed_flags(self) -> None:
        for flag in ("--allow-in-repo", "--mark-checked-as=tester"):
            proc = subprocess.run(
                [sys.executable, str(SCRIPT_PATH), "--out", "/tmp/unused-speech156-test", flag],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(proc.returncode, 0, f"expected CLI to reject {flag}")
            self.assertIn("unrecognized arguments", proc.stderr)

    def test_rejects_preexisting_directory_and_preserves_sentinel(self) -> None:
        with tempfile.TemporaryDirectory(prefix="speech156-safety-") as tmp:
            existing = Path(tmp) / "existing-dir"
            existing.mkdir()
            sentinel = existing / "sentinel.txt"
            sentinel.write_text("do-not-touch\n", encoding="utf-8")

            with self.assertRaisesRegex(ValueError, "preexisting"):
                GEN.generate_pack(existing, synth=StubSynthesizer())

            self.assertEqual(sentinel.read_text(encoding="utf-8"), "do-not-touch\n")
            self.assertEqual(sorted(p.name for p in existing.iterdir()), ["sentinel.txt"])

    def test_rejects_preexisting_file_and_preserves_sentinel(self) -> None:
        with tempfile.TemporaryDirectory(prefix="speech156-safety-") as tmp:
            sentinel = Path(tmp) / "existing-file"
            sentinel.write_text("keep-me\n", encoding="utf-8")

            with self.assertRaisesRegex(ValueError, "preexisting"):
                GEN.generate_pack(sentinel, synth=StubSynthesizer())

            self.assertEqual(sentinel.read_text(encoding="utf-8"), "keep-me\n")

    def test_rejects_symlinks_and_preserves_targets(self) -> None:
        with tempfile.TemporaryDirectory(prefix="speech156-safety-") as tmp:
            tmp_path = Path(tmp)
            real_dir = tmp_path / "real-target"
            real_dir.mkdir()
            sentinel = real_dir / "sentinel.txt"
            sentinel.write_text("safe\n", encoding="utf-8")

            # Direct symlink to preexisting directory
            link_dir = tmp_path / "link-dir"
            link_dir.symlink_to(real_dir)
            with self.assertRaisesRegex(ValueError, "symlink"):
                GEN.generate_pack(link_dir, synth=StubSynthesizer())
            self.assertEqual(sentinel.read_text(encoding="utf-8"), "safe\n")

            # Broken symlink as target
            broken_link = tmp_path / "broken-link"
            broken_link.symlink_to(tmp_path / "does-not-exist")
            with self.assertRaisesRegex(ValueError, "symlink"):
                GEN.generate_pack(broken_link, synth=StubSynthesizer())

            # Symlinked parent directory with brand-new child name
            nested_out = link_dir / "brand-new-child"
            with self.assertRaisesRegex(ValueError, "symlink"):
                GEN.generate_pack(nested_out, synth=StubSynthesizer())
            self.assertFalse((real_dir / "brand-new-child").exists())
            self.assertEqual(sentinel.read_text(encoding="utf-8"), "safe\n")

    def test_rejects_symlink_after_missing_component_is_normalized(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            target = base / "target"
            target.mkdir()
            (base / "link").symlink_to(target)
            masked = base / "missing" / ".." / "link" / "pack"
            with self.assertRaisesRegex(ValueError, "symlink"):
                GEN.generate_pack(masked, synth=StubSynthesizer())
            self.assertFalse((target / "pack").exists())

    def test_rejects_any_git_checkout_dir_or_worktree_file(self) -> None:
        with tempfile.TemporaryDirectory(prefix="speech156-safety-") as tmp:
            tmp_path = Path(tmp)

            # Standard repo with .git directory
            repo = tmp_path / "fake-repo"
            (repo / ".git").mkdir(parents=True)
            sentinel = repo / "sentinel.txt"
            sentinel.write_text("untouched\n", encoding="utf-8")
            out_in_repo = repo / "evidence" / "out"
            with self.assertRaisesRegex(ValueError, "Git checkout"):
                GEN.generate_pack(out_in_repo, synth=StubSynthesizer())
            self.assertFalse(out_in_repo.exists())
            self.assertEqual(sentinel.read_text(encoding="utf-8"), "untouched\n")

            # Git worktree with .git file
            worktree = tmp_path / "fake-worktree"
            worktree.mkdir()
            (worktree / ".git").write_text("gitdir: /somewhere/else\n", encoding="utf-8")
            out_in_wt = worktree / "out"
            with self.assertRaisesRegex(ValueError, "Git checkout"):
                GEN.generate_pack(out_in_wt, synth=StubSynthesizer())
            self.assertFalse(out_in_wt.exists())

            # Inside this actual repository
            repo_root = SCRIPT_PATH.parent.parent
            with self.assertRaisesRegex(ValueError, "repository|Git checkout"):
                GEN.generate_pack(repo_root / "tmp-should-never-exist", synth=StubSynthesizer())


class TestSpeech156GeneratorPackAndInvariants(unittest.TestCase):
    def test_generates_valid_offline_pack_with_stub_synthesis(self) -> None:
        with tempfile.TemporaryDirectory(prefix="speech156-pack-") as tmp:
            out_dir = Path(tmp) / "fresh-pack"
            synth = StubSynthesizer()
            result = GEN.generate_pack(out_dir, synth=synth)

            self.assertEqual(out_dir.stat().st_mode & 0o077, 0)
            self.assertEqual(result["sample_count"], 9)
            manifest_path = out_dir / "manifest.json"
            manifest_raw = manifest_path.read_bytes()
            pin = (out_dir / "manifest.sha256").read_text(encoding="utf-8").strip()
            self.assertEqual(pin, hashlib.sha256(manifest_raw).hexdigest())

            manifest = json.loads(manifest_raw.decode("utf-8"))
            self.assertEqual(manifest["mode"], "offline")
            self.assertEqual(manifest["evidence"], "synthetic")
            self.assertEqual(manifest["budget"]["cap_micro_usd"], 0)
            scoring = manifest["scoring"]
            self.assertEqual(scoring["weights"], {
                "words": 30, "names_numbers": 15, "reliability": 20, "speed": 15,
                "speakers": 10, "timing": 5, "cost": 5,
            })
            self.assertEqual(scoring["tie_margin"], 2)
            self.assertEqual(scoring["timing_tolerance_sec"], 2)
            self.assertEqual([(t["minutes"], t["seconds"]) for t in scoring["speed_targets"]],
                             [(1, 10), (10, 30), (30, 60), (60, 120), (120, 240)])

            expected_offline_controls = {
                "control-exact",
                "control-whisper-shape",
                "control-gpt-no-align",
                "control-disq-checks",
            }
            expected_unavailable = {
                "openai-whisper-1",
                "openai-gpt-transcribe-local-align",
                "deepgram-nova-3",
                "assemblyai-stt-3-7",
            }

            cands_by_id = {c["id"]: c for c in manifest["candidates"]}
            self.assertEqual(set(cands_by_id.keys()), expected_offline_controls | expected_unavailable)

            for cid in expected_unavailable:
                cand = cands_by_id[cid]
                self.assertEqual(cand["adapter"], "unavailable")
                self.assertTrue(cand["unavailable_reason"])

            for sample in manifest["samples"]:
                # Only offline control IDs may appear in sample.destinations.
                self.assertEqual(set(sample["destinations"]), expected_offline_controls)
                self.assertTrue(expected_unavailable.isdisjoint(sample["destinations"]))

                ref_path = out_dir / sample["reference"]
                ref = json.loads(ref_path.read_text(encoding="utf-8"))
                self.assertIs(ref["checked"], False)
                self.assertEqual(ref["checked_by"], "")

                audio_path = out_dir / sample["path"]
                self.assertTrue(audio_path.is_file())
                self.assertEqual(
                    sample["sha256"],
                    hashlib.sha256(audio_path.read_bytes()).hexdigest(),
                )

    def test_scratch_audio_stays_in_private_pack_when_temp_is_in_git(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            checkout = Path(tmp) / "checkout"
            (checkout / ".git").mkdir(parents=True)
            out = Path(tmp) / "private"
            synth = StubSynthesizer()
            # tempfile caches its choice of TMPDIR. Override the cached
            # directory too so a missing explicit dir cannot pass by chance.
            with patch.dict(os.environ, TMPDIR=str(checkout)), patch.object(
                tempfile, "tempdir", str(checkout)
            ), patch.object(synth, "synthesize_turn", wraps=synth.synthesize_turn) as turn:
                GEN.generate_pack(out, synth=synth, specs=GEN.SAMPLE_SPECS[:1])
                self.assertTrue(turn.called)
                for call in turn.call_args_list:
                    scratch = call.args[3].parent
                    self.assertEqual(scratch.parent, out)
                    self.assertFalse(scratch.exists())

    def test_generated_pack_replays_through_mtbench(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "pack"
            result = GEN.generate_pack(out, synth=StubSynthesizer())
            cli = Path(tmp) / "mtbench"
            subprocess.run(
                ["go", "build", "-o", cli, "./cmd/mtbench"],
                cwd=SCRIPT_PATH.parent.parent, check=True,
            )

            def invoke(command: str, *args: str) -> str:
                proc = subprocess.run(
                    [cli, command, "--manifest", out / "manifest.json",
                     "--pin", result["manifest_sha256"], *args],
                    capture_output=True, text=True,
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)
                return proc.stdout

            self.assertIn("9 samples fingerprinted", invoke("verify"))
            shown = invoke("show", "--candidate", "control-exact", "--sample", "D1")
            self.assertIn("reference review: unchecked", shown)
            self.assertIn("inaudible span (unchecked)", shown)
            retry_view = invoke("show", "--candidate", "control-exact", "--sample", "A2")
            self.assertIn("elapsed 8.250s  extra processing 1.250s", retry_view)
            report = out / "report.json"
            output = invoke("run", "--split", "all", "--unseal-heldout", "--json", str(report))
            self.assertIn("extra 1.250s", output)
            data = json.loads(report.read_text())
            self.assertEqual(len(data["runs"]), 36)
            splits = {sp["split"]: sp for sp in data["splits"]}
            self.assertEqual(set(splits), {"dev", "heldout"})
            for sp in splits.values():
                self.assertFalse(sp["ranking"])
                candidates = {c["id"]: c for c in sp["candidates"]}
                self.assertEqual(sum(c["available"] for c in candidates.values()), 4)
                self.assertFalse(any(c["complete"] for c in candidates.values()))
                self.assertTrue(candidates["control-exact"]["eligible"])
                self.assertTrue(candidates["control-whisper-shape"]["eligible"])
                self.assertTrue(candidates["control-gpt-no-align"]["disqualified"])
                reasons = candidates["control-disq-checks"]["disqualified"]
                self.assertNotIn("checked speech", " ".join(reasons))
                expected = {"A1", "B1", "D1"} if sp["split"] == "dev" else {"B2", "D2"}
                self.assertEqual({reason.split(":")[0] for reason in reasons}, expected)

            negative = next(r for r in data["runs"]
                            if r["candidate"] == "control-disq-checks" and r["sample"] == "A2")
            self.assertEqual(negative["score"]["duplicates"], 1)
            self.assertLess(negative["score"]["categories"]["names_numbers"], 100)
            exact = next(c for c in splits["dev"]["candidates"] if c["id"] == "control-exact")
            self.assertEqual(exact["steps"], 2)
            self.assertEqual(exact["first_pass_completed"], 4)
            self.assertEqual(exact["eventual_completed"], 5)
            runs = [r for r in data["runs"] if r["candidate"] == "control-exact" and r["split"] == "dev"]
            self.assertEqual(exact["total_cost_micro_usd"], sum(r["cost_micro_usd"] for r in runs))
            retry = next(r for r in runs if r["sample"] == "A2")
            self.assertEqual(retry["status"], "completed")
            self.assertFalse(retry["first_pass"])
            self.assertEqual(retry["attempts"], 2)
            self.assertEqual(retry["failures"][0]["category"], "simulated_transcription_failure")
            self.assertEqual(retry["cost_micro_usd"], 4500 + 4500 + 500)
            self.assertAlmostEqual(retry["elapsed_sec"], 1.25 + 6.5 + 0.5)
            self.assertAlmostEqual(retry["extra_processing_sec"], 1.25)

    def test_group_c_requires_two_distinct_voices(self) -> None:
        c1 = next(s for s in GEN.SAMPLE_SPECS if s.code == "C1")
        voices = GEN.resolve_sample_voices(c1, {"Samantha", "Daniel"})
        self.assertEqual(len(set(voices.values())), 2)

        # Fallback to another distinct installed voice when Daniel is absent.
        voices_fb = GEN.resolve_sample_voices(c1, {"Samantha", "Karen"})
        self.assertEqual(voices_fb["S1"], "Samantha")
        self.assertEqual(voices_fb["S2"], "Karen")

        # Only one voice installed must fail fast.
        with self.assertRaisesRegex(ValueError, "distinct voice"):
            GEN.resolve_sample_voices(c1, {"Samantha"})

    def test_group_c_validates_actual_measured_overlap(self) -> None:
        c1 = next(s for s in GEN.SAMPLE_SPECS if s.code == "C1")
        c2 = next(s for s in GEN.SAMPLE_SPECS if s.code == "C2")

        # Normal stub durations produce real cross-speaker overlap on C1 and C2.
        with tempfile.TemporaryDirectory(prefix="speech156-overlap-") as tmp:
            out_dir = Path(tmp) / "ok"
            GEN.generate_pack(out_dir, synth=StubSynthesizer(), specs=[c1, c2])

        # Artificially short turns (1.0s) prevent S1 and S2 from overlapping -> must fail.
        with tempfile.TemporaryDirectory(prefix="speech156-no-overlap-") as tmp:
            out_dir = Path(tmp) / "short"
            with self.assertRaisesRegex(ValueError, "no measured cross-speaker overlap"):
                GEN.generate_pack(
                    out_dir,
                    synth=StubSynthesizer(fixed_turn_dur=1.0),
                    specs=[c1],
                )

    def test_speech_must_not_intersect_silence_controls(self) -> None:
        b1 = next(s for s in GEN.SAMPLE_SPECS if s.code == "B1")
        # Turn 1 starts at 5.0s, silence control 1 starts at 40.0s.
        # A 40.0s turn runs [5.0, 45.0] and intersects [40.0, 72.0] -> must fail.
        with tempfile.TemporaryDirectory(prefix="speech156-silence-") as tmp:
            out_dir = Path(tmp) / "bleed"
            with self.assertRaisesRegex(ValueError, "intersects silence control"):
                GEN.generate_pack(
                    out_dir,
                    synth=StubSynthesizer(fixed_turn_dur=40.0),
                    specs=[b1],
                )

    def test_ffmpeg_noise_commands_use_deterministic_seeds(self) -> None:
        seed1 = GEN.derive_noise_seed("D1", "background")
        seed2 = GEN.derive_noise_seed("D1", "background")
        seed_other = GEN.derive_noise_seed("D2", "background")
        self.assertEqual(seed1, seed2)
        self.assertNotEqual(seed1, seed_other)
        self.assertGreaterEqual(seed1, 0)
        self.assertLessEqual(seed1, 0xFFFFFFFF)

        inaudible_cmd = GEN.build_inaudible_ffmpeg_cmd(8.0, seed1, Path("/tmp/in.wav"))
        self.assertTrue(
            any(f"anoisesrc=color=pink:" in arg and f":seed={seed1}" in arg for arg in inaudible_cmd),
            f"expected deterministic seed in inaudible cmd: {inaudible_cmd}",
        )

        d1 = next(s for s in GEN.SAMPLE_SPECS if s.code == "D1")
        mix_cmd = GEN.build_mix_ffmpeg_cmd(d1, [(4.0, Path("/tmp/t0.wav"))], 55.0, Path("/tmp/d1.mp3"))
        expected_bg_seed = GEN.derive_noise_seed("D1", "background")
        self.assertTrue(
            any(f"anoisesrc=color=pink:" in arg and f":seed={expected_bg_seed}" in arg for arg in mix_cmd),
            f"expected deterministic background noise seed in mix cmd: {mix_cmd}",
        )


if __name__ == "__main__":
    unittest.main()
