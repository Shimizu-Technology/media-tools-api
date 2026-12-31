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
	// 100s of speech at 2 words per second, and a retry that keeps 6s of
	// every 10s: each 4s gap is short enough to look like a pause.
	twoHundred := make([]MediaSegment, 0, 10)
	fragmented := make([]MediaSegment, 0, 11)
	for i := 0; i < 10; i++ {
		twoHundred = append(twoHundred, textSeg(float64(i*10), float64(i*10+10), words(20)))
		fragmented = append(fragmented, textSeg(float64(i*10), float64(i*10+6), words(12)))
	}
	fragmented = append(fragmented, textSeg(99, 100, words(2)))
	// steadyRun builds n contiguous segments of length seconds holding w words.
	steadyRun := func(n int, length float64, w int) []MediaSegment {
		out := make([]MediaSegment, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, textSeg(float64(i)*length, float64(i+1)*length, words(w)))
		}
		return out
	}
	// Five minutes at 2.5 words per second; the retry drops one 10s segment.
	// Under 15% of the words and every window keeps over 30%, so only the
	// single-span rule can catch it.
	fiveSteady := steadyRun(30, 10, 25)
	oneSpanLost := append(append([]MediaSegment{}, fiveSteady[:10]...), fiveSteady[11:]...)
	// Two minutes in 12s segments of 30 words; the retry keeps the first 6s
	// and 15 words of each. No span reaches 8s, every window keeps over 30%
	// and half the words remain, so only the cumulative rule can catch it.
	twelves := steadyRun(10, 12, 30)
	halfEach := make([]MediaSegment, 0, 10)
	for i := 0; i < 10; i++ {
		halfEach = append(halfEach, textSeg(float64(i*12), float64(i*12+6), words(15)))
	}
	// A retry splits a 9s pause out of one long earlier segment and keeps
	// every word: the words left the gap but stayed nearby.
	splitPrior := []MediaSegment{textSeg(0, 30, words(75)), textSeg(30, 55, words(40)), textSeg(55, 85, words(75))}
	splitRetry := []MediaSegment{textSeg(0, 30, words(75)), textSeg(30, 38, words(20)), textSeg(47, 55, words(20)), textSeg(55, 85, words(75))}
	// Ten minutes of Japanese in 3s segments (16 characters each, no spaces);
	// the retry keeps only the first 315s.
	japanese := make([]MediaSegment, 0, 200)
	sentences := []string{"今日は会議の議題について話します", "来週までに予算の案をまとめます"}
	for i := 0; i < 200; i++ {
		// Alternating sentences, so no run looks like a stored loop.
		japanese = append(japanese, textSeg(float64(i*3), float64(i*3+3), sentences[i%2]))
	}
	// A minute of speech, then a stored loop of an 8-word phrase in 10s
	// segments; the retry keeps only the minute.
	longPhraseLoop := append([]MediaSegment{}, storedLoop[:6]...)
	for i := 0; i < 20; i++ {
		longPhraseLoop = append(longPhraseLoop, textSeg(60+float64(i*10), 70+float64(i*10), "Thank you so much for watching this video."))
	}
	// Earlier speech 0:00–1:00 and 1:10–5:00 at 2 words per second. The retry
	// repairs the 1:00–1:10 gap but drops 1:10–1:20 without declaring it.
	gapped := append(steadyRun(6, 10, 20), []MediaSegment{}...)
	for i := 7; i < 30; i++ {
		gapped = append(gapped, textSeg(float64(i*10), float64(i*10+10), words(20)))
	}
	repairedButLost := append(append([]MediaSegment{}, gapped[:6]...), textSeg(60, 70, words(20)))
	repairedButLost = append(repairedButLost, gapped[7:]...)
	// Five minutes of 10s segments; the retry hears a 2s pause in each and
	// 23 of every 25 words (8% fewer). The pauses must not each claim the
	// same few missing words.
	pausedRetry := make([]MediaSegment, 0, 30)
	for i := 0; i < 30; i++ {
		pausedRetry = append(pausedRetry, textSeg(float64(i*10), float64(i*10+8), words(23)))
	}
	// Five minutes of Japanese in 3s segments, retried as 12s segments
	// holding the same four sentences each. Stored word counts split on
	// spaces (100 versus 25), so only counted units are fair.
	japaneseFive := japanese[:100]
	regrouped := make([]MediaSegment, 0, 25)
	for i := 0; i < 25; i++ {
		text := ""
		for _, seg := range japaneseFive[i*4 : i*4+4] {
			text += seg.Text
		}
		regrouped = append(regrouped, textSeg(float64(i*12), float64(i*12+12), text))
	}
	// Five minutes in 10s segments; the retry keeps every word but times a
	// 1.5s pause inside each segment, and drops 1:40–1:50 entirely. The
	// tightened pauses beside the loss must not cancel it.
	pausedAndLost := make([]MediaSegment, 0, 58)
	for i := 0; i < 30; i++ {
		if i == 10 {
			continue
		}
		x := float64(i * 10)
		pausedAndLost = append(pausedAndLost, textSeg(x, x+4, words(12)), textSeg(x+5.5, x+8.5, words(13)))
	}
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
		{"speech dropped a few seconds at a time", 200, twoHundred, fragmented, 122, false, "left out speech"},
		{"a repaired gap does not hide nearby lost speech", 580, gapped, repairedButLost, 580, false, "1:10–1:20"},
		{"short pauses in a retry do not each claim the same words", 750, fiveSteady, pausedRetry, 690, true, ""},
		{"tightened pauses do not cancel a real loss beside them", 750, fiveSteady, pausedAndLost, 725, false, "1:50"},
		{"one lost span in a long recording", 750, fiveSteady, oneSpanLost, 725, false, "1:40–1:50"},
		{"short losses add up", 300, twelves, halfEach, 150, false, "left out speech"},
		{"a split-out pause keeps every word", 190, splitPrior, splitRetry, 190, true, ""},
		// The same split pause, plus a 6s loss 23s later: too small to reject
		// on its own, and the kept pause must not take the blame for it.
		// A 6s loss only 7s before a kept split pause shares its context, so
		// the pair is rejected: the retry did lose speech there (fails safe).
		{"a small loss right beside a kept split pause rejects", 190, []MediaSegment{textSeg(0, 20, words(50)), textSeg(20, 30, words(25)), textSeg(30, 55, words(40)), textSeg(55, 85, words(75))}, []MediaSegment{textSeg(0, 20, words(50)), textSeg(26, 30, words(10)), textSeg(30, 38, words(20)), textSeg(47, 55, words(20)), textSeg(55, 85, words(75))}, 175, false, "left out speech"},
		// A real 10s loss beside a 10s kept split pause: the pause's kept
		// words must not cancel the loss.
		{"a kept split pause does not cancel a real loss beside it", 190, []MediaSegment{textSeg(0, 20, words(50)), textSeg(20, 30, words(25)), textSeg(30, 55, words(40)), textSeg(55, 85, words(75))}, []MediaSegment{textSeg(0, 20, words(50)), textSeg(30, 32, words(20)), textSeg(42, 55, words(20)), textSeg(55, 85, words(75))}, 165, false, "0:20–0:30"},
		// A 6s real loss (15% of the words, too short on its own) and a kept
		// split pause 34s later: the pause kept its words, so its time must
		// not push the loss over the cumulative minimum.
		{"a kept split pause does not add to lost time", 130, []MediaSegment{textSeg(0, 10, words(20)), textSeg(10, 16, words(20)), textSeg(16, 30, words(20)), textSeg(30, 45, words(30)), textSeg(45, 65, words(40))}, []MediaSegment{textSeg(0, 10, words(20)), textSeg(16, 30, words(20)), textSeg(30, 45, words(30)), textSeg(45, 50, words(20)), textSeg(59, 65, words(20))}, 110, true, ""},
		// A whole 10s drop between two kept pauses, with sparse stretches
		// more than 15s away that the retry filled in: their extra words
		// share the drop's group but must not cancel the drop itself.
		{"repaired stretches further away do not cancel a real loss", 471, []MediaSegment{textSeg(0, 75, words(188)), textSeg(75, 85, words(10)), textSeg(85, 100, words(38)), textSeg(100, 110, words(25)), textSeg(110, 125, words(38)), textSeg(125, 135, words(10)), textSeg(135, 200, words(162))}, []MediaSegment{textSeg(0, 75, words(188)), textSeg(75, 85, words(25)), textSeg(85, 91, words(19)), textSeg(95, 100, words(19)), textSeg(110, 115, words(19)), textSeg(119, 125, words(19)), textSeg(125, 135, words(25)), textSeg(135, 200, words(162))}, 476, false, "1:40–1:50"},
		// A 6s real loss (just under the single-span minimum) and, in a
		// separate group, two kept pauses whose words moved out to the
		// group's far edges: each pause looks short locally, but the group
		// lost nothing, so its time must not push the loss over 8s.
		{"pauses in a group that lost nothing do not add lost time", 127, []MediaSegment{textSeg(0, 16, words(16)), textSeg(16, 20, words(4)), textSeg(20, 26, words(6)), textSeg(26, 30, words(4)), textSeg(30, 34, words(4)), textSeg(34, 40, words(6)), textSeg(40, 45, words(8)), textSeg(45, 50, words(5)), textSeg(50, 54, words(4)), textSeg(54, 58, words(4)), textSeg(58, 62, words(4)), textSeg(62, 66, words(4)), textSeg(66, 85, words(19)), textSeg(85, 91, words(20)), textSeg(91, 110, words(19))}, []MediaSegment{textSeg(0, 16, words(16)), textSeg(16, 20, words(7)), textSeg(20, 26, words(6)), textSeg(26, 30, words(8)), textSeg(34, 40, words(6)), textSeg(40, 45, words(2)), textSeg(45, 50, words(5)), textSeg(54, 58, words(8)), textSeg(58, 62, words(4)), textSeg(62, 66, words(7)), textSeg(66, 85, words(19)), textSeg(91, 110, words(19))}, 107, true, ""},
		{"unspaced script regrouped into longer segments", 100, japaneseFive, regrouped, 25, true, ""},
		{"unspaced script collapsing to one word in a short recording", 1, []MediaSegment{textSeg(0, 20, strings.Repeat("今日は会議の議題について話します", 4))}, []MediaSegment{textSeg(0, 20, "はい")}, 1, false, "words where your earlier transcript had"},
		{"short speech after leading silence", 60, []MediaSegment{textSeg(10, 35, words(60))}, []MediaSegment{textSeg(10, 110, words(60))}, 60, true, ""},
		{"a kept split pause is not blamed for a small loss nearby", 190, splitPrior, []MediaSegment{textSeg(0, 30, words(75)), textSeg(30, 38, words(20)), textSeg(47, 55, words(20)), textSeg(55, 70, words(38)), textSeg(76, 85, words(22))}, 175, true, ""},
		{"short memo with a stretched retry segment", 20, []MediaSegment{textSeg(0, 8, words(20))}, []MediaSegment{textSeg(0, 29.98, words(20))}, 20, true, ""},
		// Under one window of earlier speech, a retry whose last segment runs
		// on through trailing silence keeps every word.
		{"short recording with retry stretched over trailing silence", 60, []MediaSegment{textSeg(0, 25, words(60))}, []MediaSegment{textSeg(0, 100, words(60))}, 60, true, ""},
		{"short memo shifted past leading silence", 6, []MediaSegment{textSeg(0, 2.5, words(6))}, []MediaSegment{textSeg(2.6, 5, words(6))}, 6, true, ""},
		{"unspaced script losing most of a recording", 200, japanese, japanese[:105], 105, false, "left out speech"},
		{"retry drops a whole stored loop of a long phrase", 310, longPhraseLoop, firstMinute, 150, true, ""},
		{"pauses both runs heard are not loss", 45, []MediaSegment{textSeg(0, 10, words(15)), textSeg(14, 24, words(15)), textSeg(28, 38, words(15))}, []MediaSegment{textSeg(0, 9.5, words(15)), textSeg(14.5, 24, words(15)), textSeg(28, 37.5, words(15))}, 45, true, ""},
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

func TestSegmentWordUnits(t *testing.T) {
	for text, want := range map[string]float64{
		"don't stop.":       2,
		"Hello, world — ok": 3,
		"コーヒー":              2,
		"コーヒー。":             2,
		"今日は 会議":            2.5,
		"   ":               0,
		"。。。":               0,
		"♪ ♪":               0,
		"สวัสดี\u200bครับ":  5,
	} {
		if got := segmentWordUnits(text); got != want {
			t.Errorf("segmentWordUnits(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestSegmentKeyWordsKeepsCombiningMarks(t *testing.T) {
	if got := segmentKeyWords("សួស្តីថ្ងៃនេះយើងនឹងប្រជុំគ្នា"); len(got) != 1 {
		t.Fatalf("Khmer phrase split into %d tokens: %q", len(got), got)
	}
}

func TestFormatOmittedRangesSummaryCapsList(t *testing.T) {
	ranges := make([]OmittedAudioRange, 0, 7)
	for i := 0; i < 7; i++ {
		ranges = append(ranges, OmittedAudioRange{Start: float64(i * 10), End: float64(i*10 + 5)})
	}
	got := FormatOmittedRangesSummary(ranges)
	if !strings.HasSuffix(got, "and 2 more") || strings.Count(got, "–") != 5 {
		t.Fatalf("summary = %q, want five ranges and \"and 2 more\"", got)
	}
}
