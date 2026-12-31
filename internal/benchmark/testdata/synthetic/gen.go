//go:build ignore

// gen writes the synthetic benchmark fixture. Every word below is invented for
// testing; nothing comes from a real recording.
//
//	go run ./internal/benchmark/testdata/synthetic/gen.go
//
// Run it from the repository root, then commit the regenerated files and the
// digest it prints (tests read the digest from manifest.sha256).
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
)

const dir = "internal/benchmark/testdata/synthetic"

type excerpt struct {
	Start     float64 `json:"start"`
	End       float64 `json:"end"`
	Text      string  `json:"text"`
	Speaker   string  `json:"speaker,omitempty"`
	Inaudible bool    `json:"inaudible,omitempty"`
}

type entity struct {
	Text     string `json:"text"`
	Critical bool   `json:"critical"`
}

type span struct {
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	Reason string  `json:"reason,omitempty"`
}

type anchor struct {
	Word string  `json:"word"`
	Time float64 `json:"time"`
}

type reference struct {
	Sample      string    `json:"sample"`
	Checked     bool      `json:"checked"`
	CheckedBy   string    `json:"checked_by"`
	DurationSec float64   `json:"duration_sec"`
	Speakers    int       `json:"speakers"`
	Excerpts    []excerpt `json:"excerpts"`
	Entities    []entity  `json:"entities"`
	Silence     []span    `json:"silence"`
	Anchors     []anchor  `json:"anchors"`
}

type sample struct {
	code, group, split, format string
	duration                   float64
	speakers                   int
	excerpts                   []excerpt
	entities                   []entity
	silence                    []span
}

var samples = []sample{
	{code: "A1", group: "A", split: "dev", format: "m4a", duration: 45, speakers: 1,
		excerpts: []excerpt{{0, 20, "Remind me to call the vendor on Tuesday about the 250 dollar deposit for the Hagåtña office.", "S1", false}},
		entities: []entity{{"Hagåtña", false}, {"250", true}, {"Tuesday", true}}},
	{code: "A2", group: "A", split: "heldout", format: "m4a", duration: 50, speakers: 1,
		excerpts: []excerpt{{0, 24, "Note for the build: rotate the staging key before Friday and update the 3 dashboards.", "S1", false}},
		entities: []entity{{"Friday", true}, {"3", true}}},
	{code: "B1", group: "B", split: "dev", format: "wav", duration: 1800, speakers: 1,
		excerpts: []excerpt{
			{5, 30, "Good morning everyone, this is the weekly planning recording for the river cleanup.", "S1", false},
			{900, 930, "After the break we restart with the volunteer list, which now has 42 names.", "S1", false},
			{1750, 1790, "To wrap up, the next session is on the 14th at the Tamuning community center.", "S1", false},
		},
		entities: []entity{{"42", true}, {"14th", true}, {"Tamuning", false}},
		silence:  []span{{600, 660, "checked silence control"}}},
	{code: "B2", group: "B", split: "heldout", format: "wav", duration: 1500, speakers: 1,
		excerpts: []excerpt{
			{3, 28, "This is the second planning recording and it starts with the equipment budget.", "S1", false},
			{1450, 1480, "Final reminder, the equipment order closes on the 9th.", "S1", false},
		},
		entities: []entity{{"9th", true}},
		silence:  []span{{700, 760, "checked silence control"}}},
	{code: "C1", group: "C", split: "dev", format: "m4a", duration: 3600, speakers: 2,
		excerpts: []excerpt{
			{10, 30, "Let's start with the grant report, Maria can you take the draft?", "S1", false},
			{30, 45, "Yes, I will send the draft by March 3.", "S2", false},
			{1800, 1830, "The second item is the 1,500 dollar printer quote from the Dededo shop.", "S1", false},
			{3500, 3530, "So the action items are the grant draft and the printer decision next week.", "S2", false},
		},
		entities: []entity{{"Maria", false}, {"March 3", true}, {"1,500", true}, {"Dededo", false}}},
	{code: "C2", group: "C", split: "heldout", format: "m4a", duration: 2400, speakers: 2,
		excerpts: []excerpt{
			{12, 32, "Quick check in on the app release, Ken owns the store listing.", "S1", false},
			{32, 50, "I can finish the listing by the 21st if the screenshots are ready.", "S2", false},
		},
		entities: []entity{{"Ken", false}, {"21st", true}}},
	{code: "D1", group: "D", split: "dev", format: "mp3", duration: 300, speakers: 1,
		excerpts: []excerpt{
			{20, 45, "Recording from the market in Hagåtña, the fish delivery came at 6 this morning.", "S1", false},
			{120, 140, "", "S1", true},
			{200, 225, "We need 12 more coolers before the Saturday rush.", "S1", false},
		},
		entities: []entity{{"Hagåtña", false}, {"6", true}, {"12", true}}},
	{code: "D2", group: "D", split: "heldout", format: "mp3", duration: 240, speakers: 1,
		excerpts: []excerpt{{30, 55, "Windy outside the Yigo office, the generator test passed at 4 o'clock.", "S1", false}},
		entities: []entity{{"Yigo", false}, {"4", true}}},
}

type word struct {
	W     string  `json:"w"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

type segment struct {
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Text    string  `json:"text"`
	Speaker string  `json:"speaker,omitempty"`
	Words   []word  `json:"words,omitempty"`
}

type attempt struct {
	Status        string    `json:"status"`
	ErrorCategory string    `json:"error_category,omitempty"`
	ActualModel   string    `json:"actual_model"`
	ActualVersion string    `json:"actual_version"`
	ElapsedMs     *int64    `json:"elapsed_ms"`
	CostMicroUSD  *int64    `json:"cost_micro_usd"`
	Segments      []segment `json:"segments"`
	Gaps          []span    `json:"gaps"`
}

// wordTimes spreads words evenly across the excerpt; anchors use the same
// formula so a precise candidate lands exactly on them.
func wordTimes(ex excerpt) []word {
	toks := strings.Fields(ex.Text)
	var out []word
	step := (ex.End - ex.Start) / float64(len(toks))
	for i, t := range toks {
		s := ex.Start + step*float64(i)
		out = append(out, word{t, round(s), round(s + step)})
	}
	return out
}

func round(x float64) float64 { return math.Round(x*100) / 100 }

func i64(v int64) *int64 { return &v }

func target(durationSec float64) float64 {
	pts := [][2]float64{{1, 10}, {10, 30}, {30, 60}, {60, 120}, {120, 240}}
	m := durationSec / 60
	if m <= pts[0][0] {
		return pts[0][1]
	}
	for i := 1; i < len(pts); i++ {
		if m <= pts[i][0] {
			f := (m - pts[i-1][0]) / (pts[i][0] - pts[i-1][0])
			return pts[i-1][1] + f*(pts[i][1]-pts[i-1][1])
		}
	}
	return pts[len(pts)-1][1]
}

type candidate struct {
	id, model, version string
	perMinute          int64
	speed              float64 // elapsed as a fraction of the target
	speakers, words    bool
	edit               func(code string, exIdx int, text string) string
	attempts           func(code string) []string // statuses per attempt
	drop               map[string]int             // hidden omission: excerpt index dropped
	noCost, noModel    map[string]bool
}

var candidates = []candidate{
	{id: "cand-precise", model: "synthetic-speech-large", version: "2026-11-01", perMinute: 6000, speed: 0.8, speakers: true, words: true,
		edit: func(_ string, _ int, t string) string { return t },
		attempts: func(code string) []string {
			if code == "C1" {
				return []string{"failed:rate_limited", "completed"}
			}
			return []string{"completed"}
		}},
	{id: "cand-fast", model: "synthetic-speech-small", version: "2026-10-15", perMinute: 4300, speed: 0.4,
		edit: func(code string, i int, t string) string {
			switch {
			case code == "C1" && i == 2:
				return strings.Replace(t, "1,500", "1,800", 1) // fabricated amount
			case code == "B1" && i == 1:
				return strings.Replace(t, "volunteer", "volunteers", 1)
			case code == "D1" && i == 0:
				return strings.Replace(t, "Hagåtña", "Hagatna", 1) // lost local spelling
			}
			return t
		},
		attempts: func(code string) []string {
			if code == "C2" {
				return []string{"ambiguous:timeout"}
			}
			return []string{"completed"}
		}},
	{id: "cand-flawed", model: "synthetic-speech-legacy", version: "2025-06-01", perMinute: 2500, speed: 1.6, speakers: true,
		edit:     func(_ string, _ int, t string) string { return t },
		attempts: func(string) []string { return []string{"completed"} },
		drop:     map[string]int{"B1": 1},
		noCost:   map[string]bool{"D1": true},
		noModel:  map[string]bool{"A2": true}},
}

func write(path string, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		panic(err)
	}
	must(os.MkdirAll(filepath.Dir(path), 0o755))
	must(os.WriteFile(path, append(b, '\n'), 0o644))
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func main() {
	must(os.RemoveAll(filepath.Join(dir, "outputs")))
	var mSamples []map[string]any
	for _, s := range samples {
		media := []byte(fmt.Sprintf("SYNTHETIC PLACEHOLDER MEDIA %s - not audio, not a recording\n", s.code))
		mediaPath := filepath.Join("samples", strings.ToLower(s.code)+".bin")
		must(os.MkdirAll(filepath.Join(dir, "samples"), 0o755))
		must(os.WriteFile(filepath.Join(dir, mediaPath), media, 0o644))
		ref := reference{Sample: s.code, Checked: true, CheckedBy: "synthetic-fixture", DurationSec: s.duration,
			Speakers: s.speakers, Excerpts: s.excerpts, Entities: s.entities, Silence: s.silence}
		for _, ex := range s.excerpts {
			if ex.Inaudible {
				continue
			}
			ws := wordTimes(ex)
			mid := ws[len(ws)/2]
			ref.Anchors = append(ref.Anchors, anchor{strings.Trim(mid.W, ",.?"), mid.Start})
		}
		refPath := filepath.Join("references", strings.ToLower(s.code)+".json")
		write(filepath.Join(dir, refPath), ref)
		refBytes, err := os.ReadFile(filepath.Join(dir, refPath))
		must(err)
		dest := []string{"cand-precise", "cand-fast", "cand-flawed", "cand-live-pending"}
		mSamples = append(mSamples, map[string]any{
			"code": s.code, "group": s.group, "split": s.split, "path": mediaPath, "sha256": digest(media),
			"size_bytes": len(media), "duration_sec": s.duration, "language": "en", "format": s.format,
			"approved": true, "destinations": dest, "reference": refPath, "reference_sha256": digest(refBytes),
		})

		for _, c := range candidates {
			for ai, st := range c.attempts(s.code) {
				status, cat, _ := strings.Cut(st, ":")
				a := attempt{Status: status, ErrorCategory: cat, ActualModel: c.model, ActualVersion: c.version}
				el := int64(target(s.duration) * c.speed * 1000)
				cost := int64(math.Ceil(s.duration/60)) * c.perMinute
				if status != "completed" {
					el /= 4
					cost /= 4
				}
				a.ElapsedMs = &el
				a.CostMicroUSD = i64(cost)
				if c.noCost[s.code] {
					a.CostMicroUSD = nil
				}
				if c.noModel[s.code] {
					a.ActualModel, a.ActualVersion = "", ""
				}
				if status == "completed" {
					for i, ex := range s.excerpts {
						if ex.Inaudible {
							a.Gaps = append(a.Gaps, span{ex.Start, ex.End, "uncertain speech"})
							continue
						}
						if d, ok := c.drop[s.code]; ok && d == i {
							continue
						}
						seg := segment{Start: ex.Start, End: ex.End, Text: c.edit(s.code, i, ex.Text)}
						if c.speakers {
							seg.Speaker = map[string]string{"S1": "spk_0", "S2": "spk_1"}[ex.Speaker]
						}
						if c.words {
							seg.Words = wordTimes(excerpt{ex.Start, ex.End, seg.Text, "", false})
						}
						a.Segments = append(a.Segments, seg)
					}
				}
				write(filepath.Join(dir, "outputs", c.id, s.code, fmt.Sprintf("r1-a%d.json", ai+1)), a)
			}
		}
	}

	price := func(perMin int64) map[string]any {
		return map[string]any{"per_audio_minute_micro_usd": perMin, "per_request_micro_usd": 0,
			"per_mb_egress_micro_usd": 0, "per_mb_storage_micro_usd": 0}
	}
	var mCands []map[string]any
	for _, c := range candidates {
		mCands = append(mCands, map[string]any{
			"id": c.id, "kind": "speech", "adapter": "fixture", "provider": "synthetic", "model": c.model,
			"version": c.version, "preprocess": "original",
			"capabilities": map[string]any{"speakers": c.speakers, "timestamps": true},
			"steps":        []map[string]any{{"name": "transcribe", "host": "", "pricing": price(c.perMinute)}},
			"outputs":      filepath.Join("outputs", c.id),
		})
	}
	mCands = append(mCands, map[string]any{
		"id": "cand-live-pending", "kind": "speech", "adapter": "unavailable", "provider": "unassigned",
		"model": "", "version": "", "capabilities": map[string]any{"speakers": false, "timestamps": false},
		"steps": []any{}, "outputs": "", "unavailable_reason": "no approved live destination in this build",
	})
	manifest := map[string]any{
		"schema": 1, "trial_id": "synthetic-offline-demo", "revision": 1,
		"approval_ref": "synthetic fixture; no live approval", "evidence": "synthetic", "mode": "offline",
		"expires_at": "2099-01-01T00:00:00Z", "seed": 20261231, "repeats": 1, "max_attempts": 2,
		"budget": map[string]any{"cap_micro_usd": 0, "currency": "USD", "lease_seconds": 0},
		"scoring": map[string]any{
			"weights":              map[string]float64{"words": 30, "names_numbers": 15, "reliability": 20, "speed": 15, "speakers": 10, "timing": 5, "cost": 5},
			"tie_margin":           2,
			"timing_tolerance_sec": 2,
			"speed_targets":        []map[string]float64{{"minutes": 1, "seconds": 10}, {"minutes": 10, "seconds": 30}, {"minutes": 30, "seconds": 60}, {"minutes": 60, "seconds": 120}, {"minutes": 120, "seconds": 240}},
		},
		"samples": mSamples, "candidates": mCands,
	}
	write(filepath.Join(dir, "manifest.json"), manifest)
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	must(err)
	must(os.WriteFile(filepath.Join(dir, "manifest.sha256"), []byte(digest(raw)+"\n"), 0o644))
	_, err = fmt.Println(digest(raw))
	must(err)
}
