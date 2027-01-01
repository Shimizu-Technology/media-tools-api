package database

import (
	"context"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func TestMatchMediaSegmentsFindsWordFormsAndNames(t *testing.T) {
	// translate deletes characters without a partner, so a missing one would
	// quietly remove a letter. Only the seven combining accents may have none.
	if got, want := utf8.RuneCountInString(foldTo), utf8.RuneCountInString(foldFrom)-7; got != want {
		t.Fatalf("foldTo has %d characters, want %d", got, want)
	}
	for _, protocol := range segmentProtocols {
		t.Run(protocol.name, func(t *testing.T) {
			db := openPostgresProtocolDB(t, protocol.name == "simple")
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			texts := []string{
				"Carlos will order one new shelf.",
				"The Hagatna office is closed.",
				"Deliveries stop in Asan Maina first.",
				"Nina spoke after the opening.Carlos left.",
				"They drove through Dededo and Yigo.",
			}
			page := 1
			segments := make([]models.MediaSegment, len(texts))
			for i, text := range texts {
				segments[i] = models.MediaSegment{PageNumber: &page, Text: text}
			}
			pdf := &models.PDFExtraction{Filename: uuid.NewString(), OriginalName: "Words.pdf", PageCount: 1, TextContent: "words", WordCount: 1, Status: "completed"}
			if err := db.CreatePDFExtractionWithSegments(ctx, pdf, segments); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := db.ExecContext(context.Background(), `DELETE FROM pdf_extractions WHERE id=$1`, pdf.ID); err != nil {
					t.Errorf("clean up PDF: %v", err)
				}
			})
			for word, want := range map[string]int{
				"orders": 0, "shelf": 0, "Hagåtña": 1, "HAGÅTÑA": 1, "Haga\u030atn\u0303a": 1, "delivery": 2, "Asan-Maina": 2, "opened": 3, "Dededo?": 4, "Yigo's": 4,
			} {
				requireMatch(t, ctx, db, "pdf", pdf.ID, word, segments[want].ID)
			}
			// A stop word alone matches nothing. Two spellings are one term, and
			// a word under two terms counts for the first.
			matches, err := db.MatchMediaSegments(ctx, "pdf", pdf.ID, [][]string{{"the"}, {"shelves", "shelf"}, {"order"}, {"orders"}})
			if err != nil || len(matches) != 1 || len(matches[segments[0].ID]) != 2 {
				t.Errorf("matches = %v (err %v), want two terms in the first passage", matches, err)
			}
		})
	}
}
