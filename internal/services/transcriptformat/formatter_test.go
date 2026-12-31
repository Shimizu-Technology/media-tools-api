package transcriptformat

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type panicTransport struct{}

func (panicTransport) RoundTrip(*http.Request) (*http.Response, error) {
	panic("unexpected remote network call from deterministic local formatter")
}

func TestExactTokensEqual(t *testing.T) {
	source := "Testing this, and I’m still testing. One, two, three—let’s see!"
	formatted := "Testing this, and I’m still testing.\n\nOne, two, three—let’s see!"
	if !ExactTokensEqual(source, formatted) {
		t.Fatal("paragraph break only should preserve exact token identity")
	}
	for _, bad := range []string{
		"Testing this and I’m still testing.\n\nOne, two, three—let’s see!",  // dropped comma
		"testing this, and I’m still testing.\n\nOne, two, three—let’s see!", // changed case
		"Testing this, and I'm still testing.\n\nOne, two, three—let’s see!", // changed apostrophe
		"Testing this, and I’m still testing. One, three, two—let’s see!",    // reordered
	} {
		if ExactTokensEqual(source, bad) {
			t.Fatalf("ExactTokensEqual accepted modified text: %q", bad)
		}
	}
}

func TestExactTokensEqualRejectsChangedWords(t *testing.T) {
	tests := []struct {
		name      string
		formatted string
	}{
		{name: "addition", formatted: "testing this thoroughly"},
		{name: "deletion", formatted: "testing"},
		{name: "replacement", formatted: "reviewing this"},
		{name: "reordering", formatted: "this testing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if ExactTokensEqual("testing this", tt.formatted) {
				t.Fatalf("unsafe rewrite %q was accepted", tt.formatted)
			}
		})
	}
}

func TestUnpunctuatedTailBoundary(t *testing.T) {
	for _, tail := range []int{21, unpunctOrphanTail - 1, unpunctOrphanTail} {
		source := strings.Repeat("Håfa\u00a0", defaultUnpunctChunk) + strings.Repeat("東京 ", tail-1) + "Guåhan"
		result, err := New().Format(t.Context(), source)
		if err != nil {
			t.Fatal(err)
		}
		separator := " "
		if tail == unpunctOrphanTail {
			separator = "\n\n"
		}
		want := strings.Repeat("Håfa ", defaultUnpunctChunk-1) + "Håfa" + separator + strings.Repeat("東京 ", tail-1) + "Guåhan"
		if result.Text != want {
			t.Errorf("tail of %d words: got %q, want %q", tail, result.Text, want)
		}
	}
}

func TestFormatDeterministicParagraphsZeroRemoteCalls(t *testing.T) {
	origTransport := http.DefaultTransport
	http.DefaultTransport = panicTransport{}
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	source := strings.Join([]string{
		"Dr. Maria Santos opened the Hagåtña harbor review at 9:30 a.m. with 1,250 dollars remaining in the Q4 contingency.",
		"Ken asked whether the Tamuning repeater cutover on May 12 still needs an extra splice enclosure, and Maria confirmed it does.",
		"That raises the conduit budget to $4,850.00 and moves the cutover to May 19, 2027—pending final sign-off from St. Jude’s logistics.",
		"Meanwhile, the team reviewed Håfa Adai onboarding notes, café wifi stability, and Japanese notes like 東京タワーの確認が必要です。",
		"Finally, Elena volunteered to verify fiber patches before June 6; Alex will publish the rollback checklist by Friday!",
		"Everyone agreed to reconvene Monday morning with updated measurements.",
	}, " ")

	formatter := New()
	if !formatter.IsConfigured() {
		t.Fatal("local formatter must always be configured")
	}
	if err := formatter.CheckAvailability(); err != nil {
		t.Fatalf("CheckAvailability() = %v, want nil", err)
	}

	first, err := formatter.Format(context.Background(), source)
	if err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	second, err := formatter.Format(context.Background(), source)
	if err != nil {
		t.Fatalf("second Format() error = %v", err)
	}

	if first.Text != second.Text {
		t.Fatalf("formatter is not deterministic:\nfirst=%q\nsecond=%q", first.Text, second.Text)
	}
	if first.Model != Model || first.Version != Version {
		t.Fatalf("unexpected metadata: model=%q version=%q", first.Model, first.Version)
	}
	if !strings.Contains(first.Text, "\n\n") {
		t.Fatalf("expected multi-paragraph layout, got %q", first.Text)
	}
	if !ExactTokensEqual(source, first.Text) {
		t.Fatalf("Format() altered spoken tokens or punctuation:\nsource=%q\ngot=%q", source, first.Text)
	}
	if !strings.Contains(first.Text, "Dr. Maria Santos") {
		t.Fatalf("abbreviation Dr. was split unexpectedly: %q", first.Text)
	}
	if !strings.Contains(first.Text, "9:30 a.m. with") {
		t.Fatalf("abbreviation a.m. was split unexpectedly: %q", first.Text)
	}
}

func TestFormatPreservesExistingParagraphsAndUnicode(t *testing.T) {
	source := "Håfa Adai, mañana at 7:00 p.m. — don't forget 100% of the notes!\r\n\r\nSecond paragraph with emoji 🎯 and café résumé."
	result, err := New().Format(context.Background(), source)
	if err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	if !ExactTokensEqual(source, result.Text) {
		t.Fatalf("tokens changed: got %q", result.Text)
	}
	parts := strings.Split(result.Text, "\n\n")
	if len(parts) != 2 {
		t.Fatalf("got %d paragraphs, want 2: %q", len(parts), result.Text)
	}
}

func TestFormatBreaksLongUnpunctuatedSpeechWithoutRewriting(t *testing.T) {
	words := make([]string, 220)
	for i := range words {
		if i == 82 {
			words[i] = "uh,"
		} else {
			words[i] = "word"
		}
	}
	source := strings.Join(words, " ")
	result, err := New().Format(context.Background(), source)
	if err != nil {
		t.Fatalf("Format() error = %v", err)
	}
	if !ExactTokensEqual(source, result.Text) {
		t.Fatal("unpunctuated layout changed tokens")
	}
	if !strings.Contains(result.Text, "\n\n") {
		t.Fatal("expected long unpunctuated transcript to break into paragraphs")
	}
	// Should prefer breaking right after the clause comma at index 82.
	firstPara := strings.Split(result.Text, "\n\n")[0]
	if !strings.HasSuffix(firstPara, "uh,") {
		t.Fatalf("expected clause-aligned break after 'uh,', got first paragraph ending %q", firstPara[max(0, len(firstPara)-20):])
	}
}

func TestFormatRespectsCanceledContextAndEmptyInput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New().Format(ctx, "hello world"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context error = %v, want context.Canceled", err)
	}
	if _, err := New().Format(context.Background(), "   \n\t  "); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("empty input error = %v, want ErrInvalidResponse", err)
	}
	var nilFormatter *Formatter
	if _, err := nilFormatter.Format(context.Background(), "hello"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("nil formatter error = %v, want ErrNotConfigured", err)
	}
}
