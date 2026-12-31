package modelpolicy

import (
	"testing"
	"time"
)

func TestModelRetirementSchedule(t *testing.T) {
	for _, tt := range []struct {
		id, cutoff string
		operation  Operation
	}{
		{"openai/gpt-4o", "2027-01-13", Text},
		{"gpt-4o-mini-2024-07-18", "2027-01-13", Text},
		{"OPENAI/GPT-4.1-2025-04-14", "2027-01-13", Text},
		{"openai/gpt-4.1-mini:nitro:exacto", "2027-01-13", Text},
		{"openai/gpt-4o:2024-05-13", "2026-10-22", Text},
		{"openai/gpt-4o:2024-05-13:nitro", "2026-10-22", Text},
		{"openai/gpt-4o-mini-transcribe:2025-03-20:exacto", "2027-01-19", Speech},
		{"openai/gpt-4o-2024-05-13:nitro", "2026-10-22", Text},
		{"whisper-1", "2027-02-25", Speech},
		{"openai/gpt-4o-transcribe-2025-03-20", "2027-02-25", Speech},
		{"gpt-4o-mini-transcribe", "2027-02-25", Speech},
		{"gpt-4o-mini-transcribe-2025-12-15", "2027-02-25", Speech},
		{"gpt-4o-mini-transcribe-2025-03-20", "2027-01-19", Speech},
		{"gpt-4o-transcribe-diarize", "2027-02-25", Speech},
		{"fixture/future-formatter", "2027-01-13", Format},
	} {
		t.Run(tt.id, func(t *testing.T) {
			at, err := time.Parse(time.DateOnly, tt.cutoff)
			if err != nil {
				t.Fatal(err)
			}
			now := at.Add(-time.Nanosecond)
			policy := Policy{Now: func() time.Time { return now }}
			if err := policy.Check(tt.operation, tt.id); err != nil {
				t.Fatalf("blocked before cutoff: %v", err)
			}
			now = at
			if !Refused(policy.Check(tt.operation, tt.id)) {
				t.Fatal("model permitted at cutoff")
			}
		})
	}
}

func TestModelRetirementUsesCompleteModelFamilies(t *testing.T) {
	policy := Policy{Now: func() time.Time { return time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC) }}
	for _, id := range []string{"gpt-4o-audio", "gpt-4o-realtime", "fixture/gpt-4o", "gpt-4.1-custom", "gpt-4o-transcribe-next"} {
		if err := policy.Check(Text, id); err != nil {
			t.Errorf("unrelated model %s blocked: %v", id, err)
		}
	}
	for _, id := range []string{"openrouter/auto:nitro", "@preset/fixture", "allowed/model@preset/fixture"} {
		if !Refused(policy.Check(Text, id)) {
			t.Errorf("opaque model %s permitted", id)
		}
	}
}
