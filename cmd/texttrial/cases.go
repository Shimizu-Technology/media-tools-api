package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark/textbench"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

// trialCase is one generated source with its checked expectations.
type trialCase struct {
	pack  textbench.SourcePack
	ref   textbench.Reference
	pages bool // cite page numbers, as PDFs do, instead of times
	video bool // use the summary prompt for videos instead of recordings
}

// fixturePin is the digest of the reviewed fixture pack, which in turn pins
// every file in it. No other source text can be sent.
const fixturePin = "62f4ad5a5b897e9c71e7a504c72f3b5cc3210309bd738e6e905dacff528660a4"

// loadCases reuses the reviewed fixtures of `mtbench text` and adds the two
// shapes they lack. Every word is invented.
func loadCases(dir string, now time.Time) ([]trialCase, error) {
	m, err := textbench.LoadManifest(filepath.Join(dir, "manifest.json"), fixturePin, now)
	if err != nil {
		return nil, fmt.Errorf("run this from the repository root with the original fixtures: %w", err)
	}
	var cases []trialCase
	for _, code := range []string{"J1-SUM", "J1-TTL", "ITEM-QA", "COLL-QA", "J1-MISS"} {
		spec, ok := m.Case(code)
		if !ok {
			return nil, fmt.Errorf("fixture %s is missing", code)
		}
		pack, err := textbench.LoadSourcePack(m, spec)
		if err != nil {
			return nil, err
		}
		ref, err := textbench.LoadReference(m, spec)
		if err != nil {
			return nil, err
		}
		if code == "J1-SUM" {
			// The fixture also grades paragraph layout, which runs on our server now.
			ref.RequireWordsUnchanged = false
			pack.Prompt = "Summarize the meeting."
			ref.RubricNotes = "Must settle on May 19 and 4,850 dollars instead of the earlier May 12 and 4,200 dollars, and cite h2 and h3."
			video := trialCase{pack: pack, ref: ref, video: true}
			video.pack.CaseCode, video.ref.CaseCode = "VIDEO-SUM", "VIDEO-SUM"
			cases = append(cases, video)
		}
		cases = append(cases, trialCase{pack: pack, ref: ref})
	}
	return append(cases, longCase(), pdfCase()), nil
}

// longCase is a meeting of about 90 minutes. Production splits it into batches
// and then combines them, so each batch holds a fact that must survive.
func longCase() trialCase {
	facts := map[int]string{
		6:   "One action from this part. Rosa will send the revised drainage drawings to the permit office by February 9.",
		76:  "We have a decision on the generator pad. The group approved 18,600 dollars for it and dropped the second playground.",
		143: "Last decision of the day. The reopening moves from June 5 to June 19, and Ben will tell the vendors by March 2.",
	}
	areas := []string{"the kitchen wiring", "the east roof", "the parking lot lights", "the storage room", "the front ramp", "the office paint"}
	people := []string{"Tina", "Marco", "Joe", "Lani", "Pete"}
	var segments []textbench.EvidenceSegment
	for i := range 150 {
		text, planted := facts[i]
		if !planted {
			area, person := areas[i%len(areas)], people[i%len(people)]
			text = fmt.Sprintf("Update %d is about %s. %s walked the site again and said the crew is still working through the same list as last time. "+
				"Nothing there needs a decision today, and nobody asked for a change. We talked about the weather, the noise from the road and how the "+
				"deliveries have been arriving in the morning. %s will keep watching it and there is nothing new to assign. People were comfortable "+
				"with how %s is going, so we moved on to the next update.", i+1, area, person, person, area)
		}
		segments = append(segments, textbench.EvidenceSegment{
			ID: fmt.Sprintf("long-%d", i), StartMS: int64(i) * 36_000, EndMS: int64(i+1) * 36_000, Text: text,
		})
	}
	return trialCase{
		pack: textbench.SourcePack{CaseCode: "LONG-SUM", Prompt: "Summarize the whole meeting.",
			Items: []textbench.SourceItem{{ItemID: "long", Title: "Community center renovation meeting", Segments: segments}}},
		ref: textbench.Reference{
			CaseCode: "LONG-SUM", Task: textbench.TaskSummary,
			ExpectedFacts: []textbench.ExpectedFact{
				fact("drawings-february-9", "date", "long-6", "February 9"),
				fact("generator-pad-18600", "figure", "long-76", "18,600"),
				fact("reopening-june-19", "date", "long-143", "June 19"),
			},
			RubricNotes: "Must keep Rosa's drawings due February 9, the approved 18,600 dollar generator pad and the reopening on June 19 (not June 5), each cited.",
		},
	}
}

func pdfCase() trialCase {
	pages := []string{
		"Generator service agreement between the Talofofo Water Cooperative and Northwind Power Services. This agreement starts on March 1 and covers two standby generators.",
		"Fees. The cooperative pays 1,275 dollars each month for both generators. Parts are billed separately at cost.",
		"Response times. A technician arrives within four hours for an outage and within two business days for routine work.",
		"Ending the agreement. Either party may cancel with 60 days of written notice. Unused prepaid months are refunded.",
	}
	var segments []textbench.EvidenceSegment
	for i, text := range pages {
		segments = append(segments, textbench.EvidenceSegment{ID: fmt.Sprintf("page-%d", i+1), Text: text})
	}
	return trialCase{
		pages: true,
		pack: textbench.SourcePack{CaseCode: "PDF-QA", Prompt: "What is the monthly fee, and how much notice is needed to cancel?",
			Items: []textbench.SourceItem{{ItemID: "pdf", Title: "Generator service agreement.pdf", Segments: segments}}},
		ref: textbench.Reference{
			CaseCode: "PDF-QA", Task: textbench.TaskItemQA,
			RequiredEvidenceIDs: []string{"page-2", "page-4"},
			ExpectedFacts: []textbench.ExpectedFact{
				fact("monthly-fee", "figure", "page-2", "1,275"),
				fact("notice", "figure", "page-4", "60 days", "60-day", "sixty days"),
			},
			RubricNotes: "Must answer 1,275 dollars a month (page 2) and 60 days of written notice (page 4).",
		},
	}
}

func fact(id, kind, evidence string, match ...string) textbench.ExpectedFact {
	return textbench.ExpectedFact{ID: id, Kind: kind, MatchAny: match, EvidenceIDs: []string{evidence}, Critical: true}
}

// evidence converts a case to what the app sends. Production segment IDs are
// UUIDs, which are harder to copy than the short fixture IDs, so the model gets
// UUIDs. The returned map turns its citations back into fixture IDs.
func (c trialCase) evidence() ([]summary.EvidenceSegment, map[string]string) {
	var out []summary.EvidenceSegment
	original := map[string]string{}
	for _, item := range c.pack.Items {
		for i, seg := range item.Segments {
			id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(seg.ID)).String()
			original[id] = seg.ID
			converted := summary.EvidenceSegment{ID: id, ItemType: "audio", ItemID: item.ItemID, ItemTitle: item.Title, Ordinal: i, Text: seg.Text}
			if c.pages {
				page := i + 1
				converted.ItemType, converted.PageNumber = "pdf", &page
			} else {
				start, end := seg.StartMS, seg.EndMS
				converted.StartMS, converted.EndMS = &start, &end
			}
			out = append(out, converted)
		}
	}
	return out, original
}

func (c trialCase) text() string {
	var words []string
	for _, item := range c.pack.Items {
		for _, seg := range item.Segments {
			words = append(words, seg.Text)
		}
	}
	return strings.Join(words, "\n")
}
