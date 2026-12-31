package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixture = "../../internal/benchmark/testdata/synthetic"

func pin(t *testing.T) string {
	raw, err := os.ReadFile(filepath.Join(fixture, "manifest.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func mtbench(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRunWritesLabeledReport(t *testing.T) {
	jsonPath := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(jsonPath, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(jsonPath, 0644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := mtbench("run", "--manifest", filepath.Join(fixture, "manifest.json"), "--pin", pin(t), "--json", jsonPath)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"SYNTHETIC FIXTURES", "cand-live-pending: UNAVAILABLE", "DISQUALIFIED", "cost unknown", "first-pass 3/4  eventual 4/4", "recommendation: none: synthetic"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	info, err := os.Stat(jsonPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("report must be private: %v %v", info, err)
	}
	var rep map[string]any
	raw, setupErr := os.ReadFile(jsonPath)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	if err := json.Unmarshal(raw, &rep); err != nil || rep["evidence"] != "synthetic" {
		t.Fatalf("report %v %v", rep["evidence"], err)
	}
}

func TestRefusals(t *testing.T) {
	m := filepath.Join(fixture, "manifest.json")
	cases := map[string][]string{
		"no pin":          {"run", "--manifest", m},
		"wrong pin":       {"run", "--manifest", m, "--pin", strings.Repeat("0", 64)},
		"network":         {"run", "--manifest", m, "--pin", pin(t), "--allow-network"},
		"sealed held-out": {"run", "--manifest", m, "--pin", pin(t), "--split", "heldout"},
		"sealed show":     {"show", "--manifest", m, "--pin", pin(t), "--candidate", "cand-fast", "--sample", "A2"},
		"missing ledger":  {"ledger", "status", "--dir", filepath.Join(t.TempDir(), "nope"), "--trial", "x"},
	}
	for name, args := range cases {
		code, out, errOut := mtbench(args...)
		if code == 0 || !strings.Contains(errOut, "refused") || strings.Contains(out, "total ") {
			t.Errorf("%s: exit %d out %q err %q", name, code, out, errOut)
		}
	}
}

func TestShowAndVerify(t *testing.T) {
	m := filepath.Join(fixture, "manifest.json")
	code, out, errOut := mtbench("show", "--manifest", m, "--pin", pin(t), "--candidate", "cand-fast", "--sample", "C1")
	if code != 0 {
		t.Fatal(errOut)
	}
	for _, want := range []string{"reference review: checked", "recorded model synthetic-speech-small@2026-10-15", "reference : The second item is the 1,500", "hypothesis: The second item is the 1,800", "anchors:", "cost $"} {
		if !strings.Contains(out, want) {
			t.Errorf("show missing %q:\n%s", want, out)
		}
	}
	code, out, errOut = mtbench("verify", "--manifest", m, "--pin", pin(t))
	if code != 0 || !strings.Contains(out, "8 samples fingerprinted") {
		t.Fatalf("verify %d %s %s", code, out, errOut)
	}
	dir := t.TempDir()
	code, out, _ = mtbench("ledger", "status", "--dir", dir, "--trial", "demo")
	if code != 0 || !strings.Contains(out, "records 0") {
		t.Fatalf("status %d %s", code, out)
	}
}

func TestReportWriteErrorFailsCommand(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "closed")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	if run([]string{"run", "--manifest", filepath.Join(fixture, "manifest.json"), "--pin", pin(t)}, f, &logs) == 0 {
		t.Fatal("lost output reported as success")
	}
}

func TestVerifyChecksReferencePins(t *testing.T) {
	dst := t.TempDir()
	err := filepath.Walk(fixture, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(fixture, p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	refPath := filepath.Join(dst, "references", "a1.json")
	raw, err := os.ReadFile(refPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(refPath, append(raw, ' '), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := mtbench("verify", "--manifest", filepath.Join(dst, "manifest.json"), "--pin", pin(t))
	if code == 0 || !strings.Contains(errOut, "refused") {
		t.Fatalf("verify must refuse tampered reference: exit %d err %q", code, errOut)
	}
}

func TestManifestModes(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err = json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["evidence"] = "live"
	m["budget"] = map[string]any{"currency": "USD", "lease_seconds": 60, "cap_micro_usd": 1000}
	for _, mode := range []string{"live", "offline"} {
		m["mode"] = mode
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range []string{"verify", "show", "run"} {
			args := []string{cmd, "--manifest", path, "--pin", fmt.Sprintf("%x", sha256.Sum256(b))}
			if cmd == "show" {
				args = append(args, "--candidate", "cand-fast", "--sample", "C1")
			}
			code, _, msg := mtbench(args...)
			if mode == "live" && (code == 0 || !strings.Contains(msg, "live adapters")) || mode == "offline" && code != 0 {
				t.Errorf("%s mode %s code=%d: %s", cmd, mode, code, msg)
			}
		}
	}
}

func TestReportDestination(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.json")
	if err := writeReport(path, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("new report permissions: %v %v", info, err)
	}
	if err := writeReport(dir, []byte("second")); err == nil {
		t.Fatal("directory accepted")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected temporary reports: %v %v", entries, err)
	}
}
