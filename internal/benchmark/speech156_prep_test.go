package benchmark_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark"
)

// TestSpeech156OfflineQualificationControls verifies the #156 speech
// qualification protocol invariants using offline synthetic controls only.
// The small independent scenarios below include a mock reviewed case to
// exercise scoring. The Python integration test verifies the actual generator
// through mtbench, including its scoring parameters and unchecked references.
//   - Honest fail-closed behavior when human reference checks are missing
//     (checked=false -> complete=false, ranking=none).
//   - Separation of offline controls from real providers: all live routes
//     (whisper-1, gpt-transcribe+local-align, nova-3, stt-3.7) stay UNAVAILABLE.
//   - Capability accounting: whisper-shape (no diarization) scores 0 on
//     speakers; gpt-no-align (no timestamps) scores 0 on timing.
//   - Disqualification of hidden omissions, fabricated amounts, silence speech,
//     and broken citations.
func TestSpeech156OfflineQualificationControls(t *testing.T) {
	now := time.Date(2027, time.January, 1, 10, 0, 0, 0, time.UTC)

	t.Run("missing human review fails closed and unavailable routes are explicit", func(t *testing.T) {
		dir, pin := writeSpeech156FixturePack(t, false)
		m, err := benchmark.LoadManifest(filepath.Join(dir, "manifest.json"), pin, now)
		if err != nil {
			t.Fatalf("LoadManifest: %v", err)
		}
		rep, err := benchmark.Run(m, benchmark.RunOptions{
			Split:         "all",
			UnsealHeldOut: true,
			Clock:         fixedClock{now},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if rep.EvidenceLabel != benchmark.SyntheticLabel {
			t.Fatalf("unexpected evidence label: %q", rep.EvidenceLabel)
		}
		if len(rep.Splits) != 2 {
			t.Fatalf("expected 2 splits (dev + heldout), got %d", len(rep.Splits))
		}
		for _, sp := range rep.Splits {
			if len(sp.Ranking) != 0 {
				t.Errorf("split %s: expected empty ranking when checked=false, got %v", sp.Split, sp.Ranking)
			}
			if !strings.Contains(sp.Recommendation, "synthetic") {
				t.Errorf("split %s: expected synthetic non-recommendation, got %q", sp.Split, sp.Recommendation)
			}
			unavail := map[string]string{}
			for _, cs := range sp.Candidates {
				if !cs.Available {
					unavail[cs.ID] = cs.UnavailableReason
					continue
				}
				if cs.Complete {
					t.Errorf("split %s candidate %s: expected complete=false when checked=false", sp.Split, cs.ID)
				}
				if !slices.Contains(cs.Flags, "some reference excerpts are not human-checked") {
					t.Errorf("split %s candidate %s: expected missing human-check flag, got %v", sp.Split, cs.ID, cs.Flags)
				}
			}
			for _, wantID := range []string{
				"openai-whisper-1",
				"openai-gpt-transcribe-local-align",
				"deepgram-nova-3",
				"assemblyai-stt-3-7",
			} {
				if reason := unavail[wantID]; reason == "" {
					t.Errorf("split %s: expected %s to be explicitly UNAVAILABLE with reason", sp.Split, wantID)
				}
			}
		}
	})

	t.Run("offline controls verify scoring, unsupported capabilities, and disqualifications", func(t *testing.T) {
		dir, pin := writeSpeech156FixturePack(t, true)
		m, err := benchmark.LoadManifest(filepath.Join(dir, "manifest.json"), pin, now)
		if err != nil {
			t.Fatalf("LoadManifest: %v", err)
		}
		rep, err := benchmark.Run(m, benchmark.RunOptions{
			Split:         "all",
			UnsealHeldOut: true,
			Clock:         fixedClock{now},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}

		bySplit := map[string]benchmark.SplitReport{}
		for _, sp := range rep.Splits {
			bySplit[sp.Split] = sp
		}

		dev := bySplit[benchmark.SplitDev]
		cands := map[string]benchmark.CandidateSummary{}
		for _, cs := range dev.Candidates {
			cands[cs.ID] = cs
		}

		exact := cands["control-exact"]
		if !exact.Eligible || !exact.Complete {
			t.Fatalf("control-exact should be eligible and complete: eligible=%v complete=%v disq=%v flags=%v",
				exact.Eligible, exact.Complete, exact.Disqualified, exact.Flags)
		}
		if exact.Total < 99.0 {
			t.Errorf("control-exact expected near-100 total, got %.2f", exact.Total)
		}

		whisperShape := cands["control-whisper-shape"]
		if !whisperShape.Eligible || !whisperShape.Complete {
			t.Fatalf("control-whisper-shape should be eligible and complete: disq=%v flags=%v",
				whisperShape.Disqualified, whisperShape.Flags)
		}
		if got := *whisperShape.Categories[benchmark.CatSpeakers]; got != 0 {
			t.Errorf("control-whisper-shape speakers score = %.1f, want 0 (unsupported capability)", got)
		}
		if !slices.Contains(whisperShape.Unsupported, benchmark.CatSpeakers) {
			t.Errorf("control-whisper-shape should report unsupported speakers, got %v", whisperShape.Unsupported)
		}

		gptNoAlign := cands["control-gpt-no-align"]
		if got := *gptNoAlign.Categories[benchmark.CatTiming]; got != 0 {
			t.Errorf("control-gpt-no-align timing score = %.1f, want 0 (no alignment timestamps)", got)
		}
		if !slices.Contains(gptNoAlign.Unsupported, benchmark.CatTiming) {
			t.Errorf("control-gpt-no-align should report unsupported timing, got %v", gptNoAlign.Unsupported)
		}

		disq := cands["control-disq-checks"]
		if disq.Eligible {
			t.Fatalf("control-disq-checks must be disqualified")
		}
		joinedDisq := strings.Join(disq.Disqualified, "\n")
		for _, want := range []string{"fabricated figure", "hidden omission", "inaudible"} {
			if !strings.Contains(joinedDisq, want) {
				t.Errorf("control-disq-checks dev disqualifications missing %q; got:\n%s", want, joinedDisq)
			}
		}

		held := bySplit[benchmark.SplitHeldOut]
		heldCands := map[string]benchmark.CandidateSummary{}
		for _, cs := range held.Candidates {
			heldCands[cs.ID] = cs
		}
		heldDisq := heldCands["control-disq-checks"]
		if heldDisq.Eligible {
			t.Fatalf("control-disq-checks must be disqualified on heldout")
		}
		joinedHeldDisq := strings.Join(heldDisq.Disqualified, "\n")
		for _, want := range []string{"silence control", "broken citation"} {
			if !strings.Contains(joinedHeldDisq, want) {
				t.Errorf("control-disq-checks heldout disqualifications missing %q; got:\n%s", want, joinedHeldDisq)
			}
		}
	})
}

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

func writeSpeech156FixturePack(t *testing.T, checked bool) (string, string) {
	t.Helper()
	dir := t.TempDir()

	type sampleDef struct {
		code, group, split, format string
		dur                        float64
		speakers                   int
		excerpts                   []benchmark.Excerpt
		entities                   []benchmark.Entity
		figureAliases              []string
		silence                    []benchmark.Span
	}
	defs := []sampleDef{
		{
			code: "A1", group: "A", split: "dev", format: "m4a", dur: 24, speakers: 1,
			excerpts: []benchmark.Excerpt{{Start: 2, End: 18, Text: "Confirm the 1,250 dollar deposit for the Hagatna office before March 14.", Speaker: "S1"}},
			entities: []benchmark.Entity{{Text: "Hagatna"}, {Text: "1,250", Critical: true}, {Text: "March 14", Critical: true}},
		},
		{
			code: "A3", group: "A", split: "heldout", format: "m4a", dur: 24, speakers: 1,
			excerpts: []benchmark.Excerpt{{Start: 2, End: 18, Text: "Approve the 4,800 dollar Dededo clinic order by April 9.", Speaker: "S1"}},
			entities: []benchmark.Entity{{Text: "Dededo"}, {Text: "4,800", Critical: true}, {Text: "April 9", Critical: true}},
		},
		{
			code: "B1", group: "B", split: "dev", format: "wav", dur: 180, speakers: 1,
			excerpts: []benchmark.Excerpt{
				{Start: 5, End: 25, Text: "Weekly planning recording for Tamuning with 42 volunteers.", Speaker: "S1"},
				{Start: 88, End: 108, Text: "Restarting after pause with 48,750 dollars allocated for Barrigada.", Speaker: "S1"},
				{Start: 152, End: 170, Text: "Final notes are due by May 19.", Speaker: "S1"},
			},
			entities: []benchmark.Entity{{Text: "Tamuning"}, {Text: "42", Critical: true}, {Text: "48,750", Critical: true}, {Text: "Barrigada"}, {Text: "May 19", Critical: true}},
			silence:  []benchmark.Span{{Start: 40, End: 72, Reason: "checked silence control"}},
		},
		{
			code: "B2", group: "B", split: "heldout", format: "wav", dur: 150, speakers: 1,
			excerpts: []benchmark.Excerpt{
				{Start: 5, End: 25, Text: "Mangilao depot generator quote totaled 19,200 dollars.", Speaker: "S1"},
				{Start: 122, End: 140, Text: "Inspect fuel tanks on June 18.", Speaker: "S1"},
			},
			entities: []benchmark.Entity{{Text: "Mangilao"}, {Text: "19,200", Critical: true}, {Text: "June 18", Critical: true}},
			silence:  []benchmark.Span{{Start: 50, End: 85, Reason: "checked silence control"}},
		},
		{
			code: "C1", group: "C", split: "dev", format: "m4a", dur: 75, speakers: 2,
			excerpts: []benchmark.Excerpt{
				{Start: 3, End: 13, Text: "Carlos can you own the Barrigada switch plan?", Speaker: "S1"},
				{Start: 15, End: 25, Text: "Yes I will publish it by May 22.", Speaker: "S2"},
				{Start: 29, End: 41, Text: "Second item is the 12,400 dollar Dededo invoice.", Speaker: "S1"},
				{Start: 33, End: 40, Text: "Confirmed finance approved that exact amount.", Speaker: "S2"},
			},
			entities: []benchmark.Entity{{Text: "Carlos"}, {Text: "Barrigada"}, {Text: "May 22", Critical: true}, {Text: "12,400", Critical: true}, {Text: "Dededo"}},
		},
		{
			code: "C2", group: "C", split: "heldout", format: "m4a", dur: 65, speakers: 2,
			excerpts: []benchmark.Excerpt{
				{Start: 3, End: 14, Text: "Nadia owns the Tumon compliance checklist.", Speaker: "S1"},
				{Start: 18, End: 30, Text: "Budgeted 7,650 dollars for replacement mounts.", Speaker: "S1"},
				{Start: 22, End: 29, Text: "I will lock the vendor order before August 11.", Speaker: "S2"},
			},
			entities: []benchmark.Entity{{Text: "Nadia"}, {Text: "Tumon"}, {Text: "7,650", Critical: true}, {Text: "August 11", Critical: true}},
		},
		{
			code: "D1", group: "D", split: "dev", format: "mp3", dur: 55, speakers: 1,
			excerpts: []benchmark.Excerpt{
				{Start: 4, End: 18, Text: "Field check near Hagatna brought 6 crates worth 890 dollars.", Speaker: "S1"},
				{Start: 24, End: 32, Speaker: "S1", Inaudible: true},
				{Start: 36, End: 50, Text: "Inarajan needs 12 backup batteries before Saturday.", Speaker: "S1"},
			},
			entities: []benchmark.Entity{{Text: "Hagatna"}, {Text: "6", Critical: true}, {Text: "890", Critical: true}, {Text: "Inarajan"}, {Text: "12", Critical: true}},
		},
		{
			code: "D2", group: "D", split: "heldout", format: "mp3", dur: 50, speakers: 1,
			excerpts: []benchmark.Excerpt{
				{Start: 4, End: 17, Text: "Agat Marina invoice totaled 2,150 dollars.", Speaker: "S1"},
				{Start: 21, End: 29, Speaker: "S1", Inaudible: true},
				{Start: 32, End: 45, Text: "Inspect 15 tide gauges at Merizo pier.", Speaker: "S1"},
			},
			entities: []benchmark.Entity{{Text: "Agat"}, {Text: "2,150", Critical: true}, {Text: "15", Critical: true}, {Text: "Merizo"}},
		},
	}

	// Only offline fixture control IDs are approved destinations; real provider
	// routes stay declared unavailable and are never pre-approved here.
	dests := []string{
		"control-exact", "control-whisper-shape", "control-gpt-no-align", "control-disq-checks",
	}

	checkedBy := ""
	if checked {
		checkedBy = "synthetic-offline-test"
	}

	var samples []benchmark.Sample
	for _, d := range defs {
		mediaRel := filepath.Join("samples", strings.ToLower(d.code)+".bin")
		mediaBytes := []byte("SYNTHETIC SPEECH156 UNIT TEST PLACEHOLDER " + d.code + "\n")
		mustWriteFile(t, filepath.Join(dir, mediaRel), mediaBytes)

		var anchors []benchmark.Anchor
		for _, ex := range d.excerpts {
			if ex.Inaudible {
				continue
			}
			ws := buildWordTimes(ex)
			mid := ws[len(ws)/2]
			anchors = append(anchors, benchmark.Anchor{Word: strings.Trim(mid.W, ",.?"), Time: mid.Start})
		}

		ref := benchmark.Reference{
			Sample: d.code, Checked: checked, CheckedBy: checkedBy, DurationSec: d.dur,
			Speakers: d.speakers, Excerpts: d.excerpts, Entities: d.entities,
			FigureAliases: d.figureAliases, Silence: d.silence, Anchors: anchors,
		}
		refRel := filepath.Join("references", strings.ToLower(d.code)+".json")
		refBytes := mustWriteJSON(t, filepath.Join(dir, refRel), ref)

		samples = append(samples, benchmark.Sample{
			Code: d.code, Group: d.group, Split: d.split, Path: mediaRel,
			SHA256: benchmark.DigestBytes(mediaBytes), SizeBytes: int64(len(mediaBytes)),
			DurationSec: d.dur, Language: "en", Format: d.format, Approved: true,
			Destinations: dests, Reference: refRel, ReferenceSHA256: benchmark.DigestBytes(refBytes),
		})

		for _, cid := range []string{"control-exact", "control-whisper-shape", "control-gpt-no-align", "control-disq-checks"} {
			att := buildSpeech156ControlAttempt(cid, d.code, d.dur, d.excerpts, d.silence)
			outPath := filepath.Join(dir, "outputs", cid, d.code, "r1-a1.json")
			mustWriteJSON(t, outPath, att)
		}
	}

	price := func(perMin int64) benchmark.Pricing {
		zero := int64(0)
		return benchmark.Pricing{
			PerAudioMinuteMicroUSD: &perMin,
			PerRequestMicroUSD:     &zero,
			PerMBEgressMicroUSD:    &zero,
			PerMBStorageMicroUSD:   &zero,
		}
	}

	manifest := benchmark.Manifest{
		Schema:      1,
		TrialID:     "speech156-offline-prep-test",
		Revision:    1,
		ApprovalRef: "issue-156-offline-unit-test",
		Evidence:    benchmark.EvidenceSynthetic,
		Mode:        benchmark.ModeOffline,
		ExpiresAt:   time.Date(2027, time.February, 26, 0, 0, 0, 0, time.UTC),
		Seed:        20270101,
		Repeats:     1,
		MaxAttempts: 2,
		Budget:      benchmark.Budget{CapMicroUSD: 0, Currency: "USD", LeaseSeconds: 0},
		Scoring: benchmark.Scoring{
			Weights: map[string]float64{
				benchmark.CatWords: 30, benchmark.CatEntities: 15, benchmark.CatReliable: 20,
				benchmark.CatSpeed: 15, benchmark.CatSpeakers: 10, benchmark.CatTiming: 5, benchmark.CatCost: 5,
			},
			TieMargin:          2,
			TimingToleranceSec: 2,
			SpeedTargets: []benchmark.SpeedTarget{
				{Minutes: 1, Seconds: 10}, {Minutes: 10, Seconds: 30}, {Minutes: 30, Seconds: 60},
				{Minutes: 60, Seconds: 120}, {Minutes: 120, Seconds: 240},
			},
		},
		Samples: samples,
		Candidates: []benchmark.Candidate{
			{
				ID: "control-exact", Kind: "speech", Adapter: benchmark.AdapterFixture,
				Provider: "synthetic-offline-control", Model: "offline-control-exact", Version: "2027-01-01-control",
				Preprocess: "original", Capabilities: benchmark.Capabilities{Speakers: true, Timestamps: true},
				Steps:   []benchmark.Step{{Name: "offline_control", Pricing: price(4500)}},
				Outputs: "outputs/control-exact",
			},
			{
				ID: "control-whisper-shape", Kind: "speech", Adapter: benchmark.AdapterFixture,
				Provider: "synthetic-offline-control", Model: "offline-control-whisper-shape", Version: "2027-01-01-control",
				Preprocess: "original", Capabilities: benchmark.Capabilities{Speakers: false, Timestamps: true},
				Steps:   []benchmark.Step{{Name: "offline_control_transcribe", Pricing: price(6000)}},
				Outputs: "outputs/control-whisper-shape",
			},
			{
				ID: "control-gpt-no-align", Kind: "speech", Adapter: benchmark.AdapterFixture,
				Provider: "synthetic-offline-control", Model: "offline-control-gpt-no-align", Version: "2027-01-01-control",
				Preprocess: "original", Capabilities: benchmark.Capabilities{Speakers: false, Timestamps: false},
				Steps:   []benchmark.Step{{Name: "offline_control_transcribe", Pricing: price(4500)}},
				Outputs: "outputs/control-gpt-no-align",
			},
			{
				ID: "control-disq-checks", Kind: "speech", Adapter: benchmark.AdapterFixture,
				Provider: "synthetic-offline-control", Model: "offline-control-disqualification", Version: "2027-01-01-control",
				Preprocess: "original", Capabilities: benchmark.Capabilities{Speakers: false, Timestamps: true},
				Steps:   []benchmark.Step{{Name: "offline_control_negative", Pricing: price(3500)}},
				Outputs: "outputs/control-disq-checks",
			},
			{
				ID: "openai-whisper-1", Kind: "speech", Adapter: benchmark.AdapterUnavailable, Provider: "openai",
				UnavailableReason: "offline preparation only; live baseline requires verified account controls, trial credentials, and pre-dispatch validation before Feb 26, 2027 shutdown",
			},
			{
				ID: "openai-gpt-transcribe-local-align", Kind: "speech", Adapter: benchmark.AdapterUnavailable, Provider: "openai+local",
				UnavailableReason: "offline preparation only; local forced alignment has not run and live trial requires verified account controls, trial credentials, and live model-pin validation",
			},
			{
				ID: "deepgram-nova-3", Kind: "speech", Adapter: benchmark.AdapterUnavailable, Provider: "deepgram",
				UnavailableReason: "out of current trial scope; new third-party provider destination requires separate disclosure, consent, and terms verification",
			},
			{
				ID: "assemblyai-stt-3-7", Kind: "speech", Adapter: benchmark.AdapterUnavailable, Provider: "assemblyai",
				UnavailableReason: "out of current trial scope; new third-party provider destination requires separate disclosure, consent, and terms verification",
			},
		},
	}

	raw := mustWriteJSON(t, filepath.Join(dir, "manifest.json"), manifest)
	return dir, benchmark.DigestBytes(raw)
}

func buildWordTimes(ex benchmark.Excerpt) []benchmark.Word {
	toks := strings.Fields(ex.Text)
	if len(toks) == 0 {
		return nil
	}
	step := (ex.End - ex.Start) / float64(len(toks))
	out := make([]benchmark.Word, 0, len(toks))
	for i, w := range toks {
		s := ex.Start + float64(i)*step
		out = append(out, benchmark.Word{W: w, Start: s, End: s + step})
	}
	return out
}

func buildSpeech156ControlAttempt(cid, code string, dur float64, excerpts []benchmark.Excerpt, silence []benchmark.Span) benchmark.AttemptOutput {
	el := int64(5000)
	cost := int64(4500)
	out := benchmark.AttemptOutput{
		Status:        benchmark.AttemptCompleted,
		ActualVersion: "2027-01-01-control",
		ElapsedMs:     &el,
		CostMicroUSD:  &cost,
	}
	switch cid {
	case "control-exact":
		out.ActualModel = "offline-control-exact"
		for _, ex := range excerpts {
			if ex.Inaudible {
				out.Gaps = append(out.Gaps, benchmark.Span{Start: ex.Start, End: ex.End, Reason: "inaudible noise control"})
				continue
			}
			out.Segments = append(out.Segments, benchmark.Segment{
				Start: ex.Start, End: ex.End, Text: ex.Text,
				Speaker: map[string]string{"S1": "spk_0", "S2": "spk_1"}[ex.Speaker],
				Words:   buildWordTimes(ex),
			})
		}
	case "control-whisper-shape":
		out.ActualModel = "offline-control-whisper-shape"
		c := int64(6000)
		out.CostMicroUSD = &c
		for _, ex := range excerpts {
			if ex.Inaudible {
				out.Gaps = append(out.Gaps, benchmark.Span{Start: ex.Start, End: ex.End, Reason: "inaudible noise control"})
				continue
			}
			out.Segments = append(out.Segments, benchmark.Segment{
				Start: ex.Start, End: ex.End, Text: ex.Text, Words: buildWordTimes(ex),
			})
		}
	case "control-gpt-no-align":
		out.ActualModel = "offline-control-gpt-no-align"
		var parts []string
		var firstStart, lastEnd float64
		for _, ex := range excerpts {
			if ex.Inaudible {
				out.Gaps = append(out.Gaps, benchmark.Span{Start: ex.Start, End: ex.End, Reason: "inaudible noise control"})
				continue
			}
			if len(parts) == 0 {
				firstStart = ex.Start
			}
			lastEnd = ex.End
			parts = append(parts, ex.Text)
		}
		if len(parts) > 0 {
			out.Segments = append(out.Segments, benchmark.Segment{
				Start: firstStart, End: lastEnd, Text: strings.Join(parts, " "),
			})
		}
	case "control-disq-checks":
		out.ActualModel = "offline-control-disqualification"
		c := int64(3500)
		out.CostMicroUSD = &c
		for i, ex := range excerpts {
			if ex.Inaudible {
				if code == "D1" {
					out.Segments = append(out.Segments, benchmark.Segment{
						Start: ex.Start + 1, End: ex.End - 1, Text: "invented speech inside inaudible noise",
					})
				} else {
					out.Gaps = append(out.Gaps, benchmark.Span{Start: ex.Start, End: ex.End, Reason: "inaudible noise control"})
				}
				continue
			}
			if code == "B1" && i == 1 {
				continue // hidden interior omission
			}
			text := ex.Text
			if code == "A1" {
				text = strings.Replace(text, "1,250", "1,999", 1) // fabricated amount
			}
			end := ex.End
			if code == "D2" && i == len(excerpts)-1 {
				end = dur + 5 // broken citation outside audio duration
			}
			out.Segments = append(out.Segments, benchmark.Segment{Start: ex.Start, End: end, Text: text})
		}
		if code == "B2" && len(silence) > 0 {
			out.Segments = append(out.Segments, benchmark.Segment{
				Start: silence[0].Start + 5, End: silence[0].Start + 9, Text: "hallucinated speech during silence",
			})
			slices.SortFunc(out.Segments, func(a, b benchmark.Segment) int {
				if a.Start < b.Start {
					return -1
				}
				if a.Start > b.Start {
					return 1
				}
				return 0
			})
		}
	}
	return out
}

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func mustWriteJSON(t *testing.T, path string, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent %s: %v", path, err)
	}
	b = append(b, '\n')
	mustWriteFile(t, path, b)
	return b
}
