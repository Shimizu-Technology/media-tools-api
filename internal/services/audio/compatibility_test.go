package audio

import (
	"encoding/json"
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
				continue // Overlap is already zero, which is a known value.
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
	if fields != 15 {
		t.Fatalf("visited %d fields, want 15", fields)
	}
	if _, ok := DecodeCheckpoint(raw, base, "other chunk"); ok {
		t.Fatal("another chunk's result was reused")
	}
}

func TestFingerprintFollowsTranscriberSettings(t *testing.T) {
	base := testFingerprint(TranscriberOptions{})
	if base.Model != "whisper-1" || base.Language != "en" || base.Alignment != AlignmentProviderSegments || !base.Complete() {
		t.Fatalf("default route changed: %+v", base)
	}
	for name, opts := range map[string]TranscriberOptions{
		"model":         {Model: "fixture-speech"},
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
