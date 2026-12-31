package textbench

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Match the digest to the ambiguous bytes: integrity alone cannot tell
// whether an earlier value was overwritten during decoding.
func TestAmbiguousReplayInput(t *testing.T) {
	for _, tc := range []struct{ name, field, replacement string }{
		{"blank-claim", `"answer":`, `"summary":{"text":"","citations":["unknown"]},"summary":null,"answer":`},
		{"case-alias", `"answer":`, `"SUMMARY":{"citations":["unknown"]},"summary":null,"answer":`},
		{"escaped-name", `"answer":`, `"summ\u0061ry":{"citations":["unknown"]},"summary":null,"answer":`},
		{"claim-citations", `"citations":`, `"citations":["unknown"],"citations":`},
		{"cost", `"cost_micro_usd":`, `"cost_micro_usd":90000,"cost_micro_usd":`},
		{"entire-payload", `"output":`, `"output":{"answer":{"text":"unsupported"}},"output":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := loadSynthetic(t)
			dir, _ := copySynthetic(t)
			m.Dir = dir
			path := filepath.Join(dir, "outputs", "cand-stronger", "ITEM-QA", "r1-a1.json")
			digest := replaceReplayField(t, path, tc.field, tc.replacement)
			writeMutatedManifest(t, filepath.Join(dir, "reviews", "cand-stronger", "ITEM-QA.r1.json"), func(doc map[string]any) { doc["attempt_sha256"] = digest })
			if _, err := Inspect(m, "cand-stronger", "ITEM-QA", 1, false); !errors.Is(err, ErrManifestInvalid) {
				t.Errorf("inspection accepted ambiguous JSON: %v", err)
			}
			if _, err := Run(m, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}}); !errors.Is(err, ErrManifestInvalid) {
				t.Errorf("run accepted ambiguous JSON: %v", err)
			}
		})
	}
}

func replaceReplayField(t *testing.T, path, field, replacement string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), field) {
		t.Fatalf("fixture missing %s", field)
	}
	modified := []byte(strings.Replace(string(raw), field, replacement, 1))
	if err := os.WriteFile(path, modified, 0600); err != nil {
		t.Fatal(err)
	}
	return DigestBytes(modified)
}

func TestReplayDecodingBoundaries(t *testing.T) {
	for _, raw := range []string{
		`{"claims":[{"a":1,"a":2}]}`,
		`{"a":1,"\u0061":2}`,
		`{"name":1,"Name":2}`,
		`{"name":1} {}`,
		`{"name":[}`,
		"{\"name\":\"\xff\"}",
	} {
		var dst map[string]any
		if err := decodeReplay([]byte(raw), &dst); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	var dst []CitedClaim
	if err := decodeReplay([]byte(`[{"text":"one"},{"text":"two"}]`), &dst); err != nil || len(dst) != 2 {
		t.Fatalf("repeated field in separate objects: %+v, %v", dst, err)
	}
	if err := decodeReplay([]byte(`[{"text":"one","unrecognized":1}]`), &dst); err == nil {
		t.Fatal("accepted unknown field")
	}
}

func TestReplayMetadataRejectsDuplicateFields(t *testing.T) {
	m := loadSynthetic(t)
	dir, path := copySynthetic(t)
	m.Dir = dir
	pin := replaceReplayField(t, path, `"schema":`, `"schema":2,"schema":`)
	if _, err := LoadManifest(path, pin, testNow); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("manifest: %v", err)
	}
	review := filepath.Join(dir, "reviews", "cand-stronger", "ITEM-QA.r1.json")
	replaceReplayField(t, review, `"verdict":`, `"verdict":"fail","verdict":`)
	if _, err := Inspect(m, "cand-stronger", "ITEM-QA", 1, false); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("review: %v", err)
	}
	cs, ok := m.Case("ITEM-QA")
	if !ok {
		t.Fatal("missing case")
	}
	cs.SourceSHA256 = replaceReplayField(t, filepath.Join(dir, cs.SourcePath), `"prompt":`, `"prompt":"other","prompt":`)
	if _, err := LoadSourcePack(m, cs); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("source: %v", err)
	}
	cs.ReferenceSHA256 = replaceReplayField(t, filepath.Join(dir, cs.ReferencePath), `"checked":`, `"checked":false,"checked":`)
	if _, err := LoadReference(m, cs); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("reference: %v", err)
	}
}
