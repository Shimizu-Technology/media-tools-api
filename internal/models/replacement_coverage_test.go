package models

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEvaluateAudioReplacementCoverage(t *testing.T) {
	tests := []struct {
		name         string
		prior        ReplacementCoverageSnapshot
		candidate    ReplacementCoverageSnapshot
		wantAccepted bool
		wantContains string
	}{
		{
			name:         "first complete transcript publishes",
			prior:        ReplacementCoverageSnapshot{},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "Hello world.", WordCount: 2},
			wantAccepted: true,
		},
		{
			name:  "first partial transcript publishes with visible gaps",
			prior: ReplacementCoverageSnapshot{},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Hello world.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":20,"reason":"silence"}]`),
			},
			wantAccepted: true,
		},
		{
			name:         "complete to complete replacement accepted",
			prior:        ReplacementCoverageSnapshot{TranscriptText: "Earlier complete words.", WordCount: 3},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "Updated complete words.", WordCount: 3},
			wantAccepted: true,
		},
		{
			name: "partial to complete full repair accepted",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":30,"reason":"silence"}]`),
			},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "Full repaired words.", WordCount: 3},
			wantAccepted: true,
		},
		{
			name: "partial to narrower subset partial accepted",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 2 sections.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":30},{"start":60,"end":90}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Better partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":65,"end":85}]`),
			},
			wantAccepted: true,
		},
		{
			name: "partial to identical gaps accepted",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":30}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Retranscribed partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":30}]`),
			},
			wantAccepted: true,
		},
		{
			name:  "complete to partial rejected",
			prior: ReplacementCoverageSnapshot{TranscriptText: "Full earlier meeting.", WordCount: 3},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Partial retry.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":30,"end":60,"reason":"low confidence"}]`),
			},
			wantAccepted: false,
			wantContains: "0:30–1:00",
		},
		{
			name: "shifted gap rejected even with same total missing length",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":20}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Shifted partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":15,"end":25}]`),
			},
			wantAccepted: false,
			wantContains: "0:20–0:25",
		},
		{
			name: "repaired large gap but introduced new small gap rejected",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":50}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Mostly repaired.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":70,"end":75}]`),
			},
			wantAccepted: false,
			wantContains: "1:10–1:15",
		},
		{
			name: "expanded gap rejected",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":20,"end":30}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Worse partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":15,"end":35}]`),
			},
			wantAccepted: false,
			wantContains: "0:15–0:20, 0:30–0:35",
		},
		{
			name:  "uncertain candidate with warning only and no ranges rejected",
			prior: ReplacementCoverageSnapshot{TranscriptText: "Earlier words.", WordCount: 2},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "New words.",
				WordCount:      2,
				QualityWarning: "Some speech was skipped.",
				OmittedRanges:  json.RawMessage(`[]`),
			},
			wantAccepted: false,
			wantContains: "uncertain coverage",
		},
		{
			name:  "uncertain candidate with malformed omitted ranges rejected",
			prior: ReplacementCoverageSnapshot{TranscriptText: "Earlier words.", WordCount: 2},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "New words.",
				WordCount:      2,
				OmittedRanges:  json.RawMessage(`not-json`),
			},
			wantAccepted: false,
			wantContains: "uncertain coverage",
		},
		{
			name:  "uncertain candidate with inverted omitted range rejected",
			prior: ReplacementCoverageSnapshot{TranscriptText: "Earlier words.", WordCount: 2},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "New words.",
				WordCount:      2,
				OmittedRanges:  json.RawMessage(`[{"start":30,"end":20}]`),
			},
			wantAccepted: false,
			wantContains: "uncertain coverage",
		},
		{
			name: "warning-only prior cannot accept still-partial candidate",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Legacy partial words.",
				WordCount:      3,
				QualityWarning: "Some speech missing.",
				OmittedRanges:  json.RawMessage(`[]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "New partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":20}]`),
			},
			wantAccepted: false,
			wantContains: "earlier transcript did not have exact missing time ranges",
		},
		{
			name: "warning-only prior accepts complete candidate",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Legacy partial words.",
				WordCount:      3,
				QualityWarning: "Some speech missing.",
				OmittedRanges:  json.RawMessage(`[]`),
			},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "Full repaired words.", WordCount: 3},
			wantAccepted: true,
		},
		{
			name:         "empty candidate rejected",
			prior:        ReplacementCoverageSnapshot{TranscriptText: "Earlier words.", WordCount: 2},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "   ", WordCount: 0},
			wantAccepted: false,
			wantContains: "no usable speech",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := EvaluateAudioReplacementCoverage(tt.prior, tt.candidate)
			if got.Accepted != tt.wantAccepted {
				t.Fatalf("Accepted = %v, want %v (reason=%q)", got.Accepted, tt.wantAccepted, got.Reason)
			}
			if !tt.wantAccepted && strings.TrimSpace(got.Reason) == "" {
				t.Fatal("expected non-empty rejection reason")
			}
			if tt.wantContains != "" && !strings.Contains(got.Reason, tt.wantContains) {
				t.Fatalf("reason = %q, want substring %q", got.Reason, tt.wantContains)
			}
		})
	}
}

func TestHasUsableTranscript(t *testing.T) {
	words := "Earlier verified words."
	for _, tc := range []struct {
		name string
		at   *AudioTranscription
		want bool
	}{
		{"nil", nil, false},
		{"completed", &AudioTranscription{Status: "completed", TranscriptText: words}, true},
		{"failed retry kept words", &AudioTranscription{Status: "failed", TranscriptText: words}, true},
		{"active retry", &AudioTranscription{Status: "processing", TranscriptText: words}, false},
		{"queued retry", &AudioTranscription{Status: "pending", TranscriptText: words}, false},
		{"failed first attempt", &AudioTranscription{Status: "failed"}, false},
		{"whitespace only", &AudioTranscription{Status: "completed", TranscriptText: " \n\t"}, false},
	} {
		if got := tc.at.HasUsableTranscript(); got != tc.want {
			t.Errorf("%s: HasUsableTranscript() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestEffectiveCoverageReportsKeptTranscript(t *testing.T) {
	kept := AudioTranscription{ID: "a1", Status: "failed", TranscriptText: "Earlier complete words.", OmittedRanges: json.RawMessage(`[]`)}
	if got := kept.EffectiveCoverage(); got.Status != "complete" || got.IsPartial {
		t.Fatalf("kept complete transcript coverage = %+v, want complete", got)
	}
	keptPartial := kept
	keptPartial.OmittedRanges = json.RawMessage(`[{"start":45,"end":70,"reason":"silence"}]`)
	if got := keptPartial.EffectiveCoverage(); got.Status != "partial" || got.MissingCount != 1 {
		t.Fatalf("kept partial transcript coverage = %+v, want partial with one gap", got)
	}
	firstFailure := AudioTranscription{ID: "a2", Status: "failed"}
	if got := firstFailure.EffectiveCoverage(); got.Status != "unknown" {
		t.Fatalf("first failure coverage = %+v, want unknown", got)
	}
}

func TestEvaluateSpeechRetention(t *testing.T) {
	// words returns n placeholder words.
	words := func(n int) string { return strings.TrimSpace(strings.Repeat("word ", n)) }
	textSeg := func(startS, endS float64, text string) MediaSegment {
		a, b := int64(startS*1000), int64(endS*1000)
		return MediaSegment{StartMS: &a, EndMS: &b, Text: text}
	}
	// seg is speech at a conversational 1.5 words per second.
	seg := func(startS, endS float64) MediaSegment {
		return textSeg(startS, endS, words(int((endS-startS)*1.5)))
	}
	// Earlier: continuous speech across a minute with short natural pauses
	// (78 words).
	prior := []MediaSegment{seg(0, 9), seg(10, 19.5), seg(21, 30), seg(31, 40), seg(42, 50), seg(51, 60)}
	// Many short losses: 100s of steady speech at 2.4 words per second.
	steady := make([]MediaSegment, 0, 20)
	for i := 0; i < 20; i++ {
		steady = append(steady, textSeg(float64(i*5), float64(i*5+5), words(12)))
	}
	holes := make([]MediaSegment, 0, 10)
	for i := 0; i < 10; i++ {
		holes = append(holes, seg(float64(i*10), float64(i*10+3)))
	}
	// An earlier segment stretched over 17s of silence, and an earlier
	// "Thank you." hallucination over 30s of music.
	stretched := []MediaSegment{textSeg(0, 20, "Okay so let's start the meeting now."), textSeg(20, 30, words(15))}
	hallucinated := []MediaSegment{textSeg(0, 10, words(20))}
	for i := 0; i < 6; i++ {
		hallucinated = append(hallucinated, textSeg(10+float64(i*5), 15+float64(i*5), "Thank you."))
	}
	hallucinated = append(hallucinated, textSeg(40, 50, words(20)))
	// Five minutes of steady speech (2.5 words per second) in 30s segments,
	// and a retry that put filler over 2:30-4:30 while keeping the time.
	fiveMinutes := make([]MediaSegment, 0, 10)
	filler := make([]MediaSegment, 0, 10)
	for i := 0; i < 10; i++ {
		start, end := float64(i*30), float64(i*30+30)
		fiveMinutes = append(fiveMinutes, textSeg(start, end, words(75)))
		if i >= 5 && i < 9 {
			filler = append(filler, textSeg(start, end, "Thank you."))
		} else {
			filler = append(filler, textSeg(start, end, words(75)))
		}
	}
	// An earlier transcript saved before loop cleanup: a minute of speech,
	// then two minutes of "Thank you for watching." every 3s.
	storedLoop := make([]MediaSegment, 0, 46)
	for i := 0; i < 6; i++ {
		storedLoop = append(storedLoop, textSeg(float64(i*10), float64(i*10+10), words(25)))
	}
	for i := 0; i < 40; i++ {
		storedLoop = append(storedLoop, textSeg(60+float64(i*3), 63+float64(i*3), "Thank you for watching."))
	}
	firstMinute := storedLoop[:6]
	for _, tc := range []struct {
		name       string
		priorWords int
		prior      []MediaSegment
		segments   []MediaSegment
		words      int
		accept     bool
		reasonHas  string
	}{
		{"same speech with shifted boundaries", 78, prior, []MediaSegment{seg(0.4, 8.6), seg(10.5, 20), seg(20.8, 29.2), seg(31.5, 40.4), seg(41.2, 49.6), seg(51.3, 59.7)}, 76, true, ""},
		{"loop cleanup left one real segment", 78, prior, []MediaSegment{seg(0, 5)}, 9, false, "0:05–1:00"},
		{"single word", 78, prior, []MediaSegment{seg(0, 0.6)}, 1, false, "left out speech"},
		{"middle section lost", 78, prior, []MediaSegment{seg(0, 19.5), seg(42, 60)}, 70, false, "0:19–0:42"},
		{"short gap within tolerance", 78, prior, []MediaSegment{seg(0, 30), seg(36, 60)}, 72, true, ""},
		{"many short losses add up", 240, steady, holes, 130, false, "left out speech"},
		{"tighter timestamps around stretched silence", 22, stretched, []MediaSegment{textSeg(0, 3, "Okay so let's start the meeting now."), textSeg(20, 30, words(15))}, 22, true, ""},
		{"retry drops a hallucination over music", 52, hallucinated, []MediaSegment{textSeg(0, 10, words(20)), textSeg(40, 50, words(20))}, 40, true, ""},
		{"untimed candidate replacing timed segments", 78, prior, nil, 70, false, "without timestamps"},
		{"filler over full segments keeps the time but not the words", 750, fiveMinutes, filler, 458, false, "2:30–4:30"},
		{"retry fixes an earlier stored loop", 310, storedLoop, firstMinute, 150, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateSpeechRetention(tc.priorWords, tc.prior, tc.words, tc.segments)
			if got.Accepted != tc.accept {
				t.Fatalf("accepted = %v, want %v (%s)", got.Accepted, tc.accept, got.Reason)
			}
			if tc.reasonHas != "" && !strings.Contains(got.Reason, tc.reasonHas) {
				t.Fatalf("reason %q does not mention %q", got.Reason, tc.reasonHas)
			}
			if !tc.accept && !strings.Contains(got.Reason, "your earlier transcript was kept") {
				t.Fatalf("reason %q must explain what was kept", got.Reason)
			}
		})
	}
	// An earlier transcript without timestamps falls back to word counts.
	if got := EvaluateSpeechRetention(84, nil, 9, []MediaSegment{seg(0, 5)}); got.Accepted {
		t.Fatalf("untimed earlier transcript accepted a 9-word replacement")
	}
	if got := EvaluateSpeechRetention(84, nil, 70, nil); !got.Accepted {
		t.Fatalf("untimed earlier transcript rejected a similar untimed replacement: %s", got.Reason)
	}
	if got := EvaluateSpeechRetention(4, nil, 1, nil); !got.Accepted {
		t.Fatalf("tiny earlier transcript rejected: %s", got.Reason)
	}
}
