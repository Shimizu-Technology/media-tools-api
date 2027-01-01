package audio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func testFingerprint(opts TranscriberOptions) Fingerprint {
	return NewTranscriberWithOptions("synthetic-key", opts).Fingerprint("source-a", Preprocessing{
		Codec: "libmp3lame", Bitrate: "64k", SampleRate: 16000, Channels: 1, ChunkSeconds: 60,
	})
}

// The invariant: a saved result is reused only when everything that produced it
// matches. Reflection visits every field, so one added later is covered too.
func TestCheckpointReuseRequiresEveryFieldToMatch(t *testing.T) {
	base := testFingerprint(TranscriberOptions{})
	raw, err := EncodeCheckpoint(base, "chunk", &TranscriptionResult{Text: "Keep these words.", Duration: 60})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := DecodeCheckpoint(raw, base, "chunk"); !ok || got.Text != "Keep these words." {
		t.Fatalf("identical attempt was not resumed: %+v %v", got, ok)
	}

	fields := 0
	var visit func(path string, pick func(*Fingerprint) reflect.Value)
	visit = func(path string, pick func(*Fingerprint) reflect.Value) {
		probe := base
		if value := pick(&probe); value.Kind() == reflect.Struct {
			for i := 0; i < value.NumField(); i++ {
				visit(path+"."+value.Type().Field(i).Name, func(f *Fingerprint) reflect.Value { return pick(f).Field(i) })
			}
			return
		}
		fields++
		for _, blank := range []bool{false, true} {
			changed := base
			value := pick(&changed)
			switch {
			case blank:
				value.SetZero()
			case value.Kind() == reflect.String:
				value.SetString(value.String() + "-changed")
			case value.Kind() == reflect.Int:
				value.SetInt(value.Int() + 1)
			default:
				t.Fatalf("%s has kind %s, which this test cannot change", path, value.Kind())
			}
			if changed == base {
				// Overlap is already zero, which is a known value. A missing
				// overlap is not: see TestMissingCheckpointFieldIsNotZero.
				continue
			}
			if changed.CheckpointKey("chunk") == base.CheckpointKey("chunk") {
				t.Errorf("%s (blank=%v) does not change the key", path, blank)
			}
			if _, ok := DecodeCheckpoint(raw, changed, "chunk"); ok {
				t.Errorf("%s (blank=%v) differs, but the result was reused", path, blank)
			}
			// Unknown on both sides is still unknown.
			if both, _ := EncodeCheckpoint(changed, "chunk", &TranscriptionResult{Text: "x"}); blank {
				if _, ok := DecodeCheckpoint(both, changed, "chunk"); ok || changed.CheckpointKey("chunk") != "" {
					t.Errorf("%s is unknown on both sides, but the result was reused", path)
				}
			}
		}
	}
	visit("Fingerprint", func(f *Fingerprint) reflect.Value { return reflect.ValueOf(f).Elem() })
	if fields != 16 {
		t.Fatalf("visited %d fields, want 16", fields)
	}
	if _, ok := DecodeCheckpoint(raw, base, "other chunk"); ok {
		t.Fatal("another chunk's result was reused")
	}
}

// A field that is absent or null is unknown, even where Go's zero value happens
// to mean something, such as no overlap or silence. Only the serialized form can
// show the difference.
func TestMissingCheckpointFieldIsNotZero(t *testing.T) {
	want := testFingerprint(TranscriberOptions{})
	raw, err := EncodeCheckpoint(want, "chunk", &TranscriptionResult{
		Text: "words", Language: "en", Duration: 60, Segments: []TranscriptionSegment{{Text: "words", Start: 1, End: 2, AvgLogprob: -0.2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// descend steps into an object or a list whose only item is "0".
	descend := func(parent any, name string) any {
		if list, ok := parent.([]any); ok {
			return list[0]
		}
		return parent.(map[string]any)[name]
	}
	var fields func(prefix []string, parent any) [][]string
	fields = func(prefix []string, parent any) [][]string {
		var paths [][]string
		switch value := parent.(type) {
		case map[string]any:
			for name, child := range value {
				path := append(append([]string(nil), prefix...), name)
				paths = append(append(paths, path), fields(path, child)...)
			}
		case []any:
			paths = fields(append(append([]string(nil), prefix...), "0"), value[0])
		}
		return paths
	}
	// edit returns the checkpoint with one change at a path in its JSON.
	edit := func(path []string, change func(parent map[string]any, name string)) []byte {
		t.Helper()
		var row any
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		parent := row
		for _, name := range path[:len(path)-1] {
			parent = descend(parent, name)
		}
		change(parent.(map[string]any), path[len(path)-1])
		edited, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		return edited
	}

	var row any
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	paths := fields(nil, row)
	// 3 parts of the row, 17 in the fingerprint, 4 in the result, 6 in its passage.
	if len(paths) != 30 {
		t.Fatalf("visited %d fields, want 30: %v", len(paths), paths)
	}
	for _, path := range paths {
		if _, ok := DecodeCheckpoint(edit(path, func(parent map[string]any, name string) { parent[name] = parent[name] }), want, "chunk"); !ok {
			t.Fatalf("%v: an unchanged checkpoint was redone", path)
		}
		// A result without passages is a shape we write ourselves.
		optional := path[len(path)-1] == "segments"
		if _, ok := DecodeCheckpoint(edit(path, func(parent map[string]any, name string) { delete(parent, name) }), want, "chunk"); ok && !optional {
			t.Errorf("%v is missing, but the result was reused", path)
		}
		if _, ok := DecodeCheckpoint(edit(path, func(parent map[string]any, name string) { parent[name] = nil }), want, "chunk"); ok {
			t.Errorf("%v is null, but the result was reused", path)
		}
	}
	if _, ok := DecodeCheckpoint(edit([]string{"result"}, func(row map[string]any, name string) { row[name] = map[string]any{} }), want, "chunk"); ok {
		t.Error("an empty result was reused as silence")
	}
	silence, err := EncodeCheckpoint(want, "chunk", &TranscriptionResult{})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := DecodeCheckpoint(silence, want, "chunk"); !ok || got.Text != "" {
		t.Errorf("saved silence was redone: %+v", got)
	}
}

// The model that ran has to be known. whisper-1 is the one route allowed to
// leave it out, and every other name has to be listed exactly.
func TestOnlyAcceptedModelNamesResume(t *testing.T) {
	for _, test := range []struct {
		name     string
		opts     TranscriberOptions
		accepted []string
		refused  []string
	}{
		{"today's route", TranscriberOptions{}, []string{"", "whisper-1"}, []string{"whisper-1-2026-12-01", "whisper", "Whisper-1"}},
		{"route without a list", TranscriberOptions{Model: "x"}, nil, []string{"", "x", "x-2026-12-01"}},
		{"alias answering as a dated version", TranscriberOptions{Model: "x", AcceptedModels: []string{"x-2026-12-01"}},
			[]string{"x-2026-12-01"}, []string{"", "x", "x-2027-03-01", "x-2026-12-01-mini"}},
		{"pinned version that is never named", TranscriberOptions{Model: "x-2026-12-01", AcceptedModels: []string{""}},
			[]string{""}, []string{"x", "x-2027-03-01"}},
	} {
		want := testFingerprint(test.opts)
		if resumable := want.CheckpointKey("chunk") != ""; resumable != (test.accepted != nil) {
			t.Errorf("%s: resumable = %v", test.name, resumable)
		}
		for _, names := range []struct {
			reported []string
			reuse    bool
		}{{test.accepted, true}, {test.refused, false}} {
			for _, reported := range names.reported {
				raw, err := EncodeCheckpoint(want, "chunk", &TranscriptionResult{Text: "words", Model: reported})
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := DecodeCheckpoint(raw, want, "chunk"); ok != names.reuse {
					t.Errorf("%s: answer naming %q reused = %v, want %v", test.name, reported, ok, names.reuse)
				}
			}
		}
	}
	// A new name on the list may mean a new model, so older results are redone.
	before := testFingerprint(TranscriberOptions{Model: "x", AcceptedModels: []string{"x-1"}})
	after := testFingerprint(TranscriberOptions{Model: "x", AcceptedModels: []string{"x-1", "x-2"}})
	if before.CheckpointKey("chunk") == after.CheckpointKey("chunk") {
		t.Error("changing the accepted names kept the old key")
	}
}

// Reads the request that is really sent. A new form field fails here until the
// fingerprint covers it, because it may change the words or times we get back.
func TestFingerprintCoversEveryRequestField(t *testing.T) {
	for name, opts := range map[string]TranscriberOptions{
		"every option set": {Model: "fixture-speech", Language: "es", Prompt: "Hagåtña", AcceptedModels: []string{""}},
		"defaults":         {Model: "fixture-speech", Language: "auto", AcceptedModels: []string{""}},
	} {
		t.Run(name, func(t *testing.T) {
			transcriber := NewTranscriberWithOptions("synthetic-key", opts)
			fingerprint := transcriber.Fingerprint("source", Preprocessing{})
			promptHash := func(prompt string) string {
				copied := *transcriber
				copied.prompt = prompt
				return copied.Fingerprint("source", Preprocessing{}).Prompt
			}
			sent := map[string]string{}
			transcriber.httpClient = &http.Client{Transport: fakeTranscriptionTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != fingerprint.Endpoint {
					t.Errorf("request went to %s, fingerprint says %s", r.URL, fingerprint.Endpoint)
				}
				_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if err != nil {
					return nil, err
				}
				form := multipart.NewReader(r.Body, params["boundary"])
				for {
					part, err := form.NextPart()
					if err == io.EOF {
						break
					}
					if err != nil {
						return nil, err
					}
					value, err := io.ReadAll(part)
					if err != nil {
						return nil, err
					}
					if _, repeated := sent[part.FormName()]; repeated {
						t.Errorf("field %s was sent twice", part.FormName())
					}
					sent[part.FormName()] = string(value)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"text":"ok"}`))}, nil
			})}
			if _, err := transcriber.Transcribe(context.Background(), bytes.NewReader([]byte("synthetic")), "a.mp3"); err != nil {
				t.Fatal(err)
			}

			// The recording itself is covered by the source and chunk hashes.
			delete(sent, "file")
			// The fingerprint names these two choices in its own way.
			if _, ok := sent["language"]; !ok {
				sent["language"] = "auto"
			}
			sent["prompt"] = promptHash(sent["prompt"])
			want := map[string]string{
				"model": fingerprint.Model, "language": fingerprint.Language, "prompt": fingerprint.Prompt,
				"temperature": fingerprint.Temperature, "response_format": fingerprint.ResponseFormat,
			}
			if !reflect.DeepEqual(sent, want) {
				t.Fatalf("the request and the fingerprint disagree; add the field to both\n sent %s\n want %s", fmt.Sprint(sent), fmt.Sprint(want))
			}
		})
	}
}

func TestFingerprintFollowsTranscriberSettings(t *testing.T) {
	base := testFingerprint(TranscriberOptions{})
	if base.Model != "whisper-1" || base.Language != "en" || base.Alignment != AlignmentProviderSegments || !base.Complete() {
		t.Fatalf("default route changed: %+v", base)
	}
	for name, opts := range map[string]TranscriberOptions{
		"model":         {Model: "fixture-speech", AcceptedModels: []string{"fixture-speech"}},
		"language":      {Language: "es"},
		"auto language": {Language: "auto"},
		"prompt":        {Prompt: "Hagåtña, Tamuning"},
	} {
		got := testFingerprint(opts)
		if got == base || !got.Complete() {
			t.Errorf("%s: fingerprint = %+v", name, got)
		}
		if strings.Contains(got.Prompt, "Tamuning") {
			t.Errorf("%s: prompt text was copied into the fingerprint", name)
		}
	}
	var missing *Transcriber
	if missing.Fingerprint("source", base.Preprocessing).Complete() {
		t.Error("a missing transcriber produced a usable fingerprint")
	}
}

func TestUnprovableCheckpointsAreRedone(t *testing.T) {
	want := testFingerprint(TranscriberOptions{})
	valid, _ := EncodeCheckpoint(want, "chunk", &TranscriptionResult{Text: "words"})
	otherModel, _ := EncodeCheckpoint(want, "chunk", &TranscriptionResult{Text: "words", Model: "fixture-substitute"})
	sameModel, _ := EncodeCheckpoint(want, "chunk", &TranscriptionResult{Text: "words", Model: "whisper-1"})
	empty, _ := EncodeCheckpoint(want, "chunk", nil)
	var newer map[string]any
	if err := json.Unmarshal(valid, &newer); err != nil {
		t.Fatal(err)
	}
	newer["fingerprint"].(map[string]any)["denoise"] = "on"
	extraField, _ := json.Marshal(newer)

	for name, raw := range map[string]string{
		"legacy result without fingerprint": `{"text":"words","language":"en","duration":60}`,
		"field from a newer version":        string(extraField),
		"provider ran another model":        string(otherModel),
		"no result":                         string(empty),
		"null":                              `null`,
		"truncated":                         string(valid[:len(valid)-3]),
		"trailing data":                     string(valid) + `{}`,
	} {
		if _, ok := DecodeCheckpoint([]byte(raw), want, "chunk"); ok {
			t.Errorf("%s: result was reused", name)
		}
	}
	if _, ok := DecodeCheckpoint(sameModel, want, "chunk"); !ok {
		t.Error("the provider confirmed the requested model, but the result was redone")
	}
}
