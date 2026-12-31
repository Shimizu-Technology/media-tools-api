package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const textFixture = "../../internal/benchmark/textbench/testdata/synthetic"

func textPin(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(textFixture, "manifest.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func TestTextRunWritesPrivateLabeledReport(t *testing.T) {
	jsonPath := filepath.Join(t.TempDir(), "text-report.json")
	code, out, errOut := mtbench("text", "run",
		"--manifest", filepath.Join(textFixture, "manifest.json"),
		"--pin", textPin(t),
		"--json", jsonPath)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{
		"SYNTHETIC TEXT FIXTURES",
		"does not prove factuality",
		"cand-direct-unavailable [unavailable/openai-direct]: UNAVAILABLE",
		"DISQUALIFIED J1-MISS: failed_to_abstain_on_missing_evidence",
		"human review incomplete",
		"recommendation: none: synthetic evidence is not provider evidence",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	info, err := os.Stat(jsonPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("report must be private 0600: %v %v", info, err)
	}
	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	var rep map[string]any
	if err := json.Unmarshal(raw, &rep); err != nil || rep["evidence"] != "synthetic" {
		t.Fatalf("unexpected report JSON: %v %v", rep["evidence"], err)
	}
}

func TestTextRefusals(t *testing.T) {
	m := filepath.Join(textFixture, "manifest.json")
	p := textPin(t)
	cases := map[string][]string{
		"no subcommand":   {"text"},
		"no pin":          {"text", "run", "--manifest", m},
		"wrong pin":       {"text", "run", "--manifest", m, "--pin", strings.Repeat("0", 64)},
		"allow network":   {"text", "run", "--manifest", m, "--pin", p, "--allow-network"},
		"sealed held-out": {"text", "run", "--manifest", m, "--pin", p, "--split", "heldout"},
		"sealed show":     {"text", "show", "--manifest", m, "--pin", p, "--candidate", "cand-stronger", "--case", "J1-HO"},
	}
	for name, args := range cases {
		code, out, errOut := mtbench(args...)
		if code == 0 || !strings.Contains(errOut, "refused") || strings.Contains(out, "ranking:") {
			t.Errorf("%s: exit %d out %q err %q", name, code, out, errOut)
		}
	}
}

func TestTextVerifyAndShow(t *testing.T) {
	m := filepath.Join(textFixture, "manifest.json")
	p := textPin(t)

	code, out, errOut := mtbench("text", "verify", "--manifest", m, "--pin", p)
	if code != 0 || !strings.Contains(out, "10 cases fingerprinted") {
		t.Fatalf("verify exit %d out=%q err=%q", code, out, errOut)
	}

	code, out, errOut = mtbench("text", "show", "--manifest", m, "--pin", p, "--candidate", "cand-stronger", "--case", "J1-SUM")
	if code != 0 {
		t.Fatalf("show exit %d err=%q", code, errOut)
	}
	for _, want := range []string{
		"SYNTHETIC TEXT FIXTURES",
		"recorded model synthetic-stronger-text@2026-12-01",
		"words_unchanged_ok: true",
		"-> h3 (3360.0s-3400.0s):",
		"human review: verdict=pass",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("show missing %q:\n%s", want, out)
		}
	}

	code, out, errOut = mtbench("text", "show", "--manifest", m, "--pin", p, "--candidate", "cand-luna", "--case", "COLL-QA")
	if code != 0 {
		t.Fatalf("show missing review exit %d err=%q", code, errOut)
	}
	if !strings.Contains(out, "human review: MISSING") {
		t.Errorf("expected missing human review notice:\n%s", out)
	}
}
