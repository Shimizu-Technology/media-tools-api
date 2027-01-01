package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark"
)

// fakeOpenAI stands in for the network. It never opens a connection.
type fakeOpenAI struct {
	mu     sync.Mutex
	status int // Answer the first request with this error.
	sent   map[string]int
}

const secretMessage = "Incorrect API key provided: sk-secret"

func (f *fakeOpenAI) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	model := "whisper-1"
	answer := `{"text":"hafa adai","language":"english","segments":[{"start":0,"end":2,"text":"hafa adai"}]}`
	if bytes.Contains(body, []byte("gpt-transcribe")) {
		model, answer = "gpt-transcribe", `{"text":"hafa adai"}`
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent[model]++
	status := http.StatusOK
	if f.status != 0 {
		status, f.status = f.status, 0
		answer = `{"error":{"message":"` + secretMessage + `","type":"invalid_request_error","code":"invalid_api_key"}}`
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
}

// trial is a pack with tones of 74 and 10 seconds. Every group needs a held-out
// recording. The spending record goes to a temporary home directory.
type trial struct {
	t         *testing.T
	pack, pin string
	fake      *fakeOpenAI
}

func newTrial(t *testing.T) *trial {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv(appKeyVariable, "")
	t.Setenv(trialKeyVariable, "fake-key-for-tests")
	trial := &trial{t: t, pack: t.TempDir(), fake: &fakeOpenAI{}}
	for name, seconds := range map[string]string{"a.wav": "74", "b.wav": "10"} {
		if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration="+seconds, "-ar", "16000", filepath.Join(trial.pack, name)).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	trial.describe(74, true)
	return trial
}

func (trial *trial) write(name, text string) {
	trial.t.Helper()
	if err := os.WriteFile(filepath.Join(trial.pack, name), []byte(text), 0o600); err != nil {
		trial.t.Fatal(err)
	}
}

// describe writes manifest.json and the references. The first recording lasts
// 74 seconds, whatever the manifest says.
func (trial *trial) describe(firstSeconds int, checked bool) {
	trial.t.Helper()
	reviewer := ""
	if checked {
		reviewer = "tester"
	}
	sample := func(code, file, split string, seconds int) string {
		trial.write(file+".json", fmt.Sprintf(`{"sample":%q,"checked":%t,"checked_by":%q,"duration_sec":%d,"speakers":1,
			"excerpts":[{"start":0,"end":%d,"speaker":"S1","text":"hafa adai"}],"entities":[]}`, code, checked, reviewer, seconds, seconds))
		digest, _, err := benchmark.DigestFile(filepath.Join(trial.pack, file+".wav"))
		if err != nil {
			trial.t.Fatal(err)
		}
		return fmt.Sprintf(`{"code":%q,"workflow":"memo","cohort":"clear","group":"tone","split":%q,"path":"%s.wav","duration_sec":%d,
			"sha256":%q,"language":"en","format":"wav","approved":true,"reference":"%s.json"}`, code, split, file, seconds, digest, file)
	}
	trial.write("manifest.json", fmt.Sprintf(`{"schema":1,"seed":1,"scoring":{"weights":{"words":30,"names_numbers":15,"reliability":20,
		"speed":15,"speakers":10,"timing":5,"cost":5},"timing_tolerance_sec":2,"speed_targets":[{"minutes":1,"seconds":10}]},
		"samples":[%s,%s]}`, sample("A1", "a", "dev", firstSeconds), sample("A2", "b", "heldout", 10)))
}

func (trial *trial) plan(capUSD string) error {
	trial.t.Helper()
	var out bytes.Buffer
	err := command(context.Background(), []string{"plan", "--pack", trial.pack, "--approval-ref", "test", "--cap-usd", capUSD, "--repeats", "1"}, &out)
	if pin := regexp.MustCompile(`pin (\w{64})`).FindStringSubmatch(out.String()); pin != nil {
		trial.pin = pin[1]
	}
	return err
}

func (trial *trial) mustPlan(capUSD string) *trial {
	trial.t.Helper()
	if err := trial.plan(capUSD); err != nil {
		trial.t.Fatal(err)
	}
	return trial
}

func (trial *trial) run(extra ...string) (string, error) {
	trial.fake.sent = map[string]int{}
	original := http.DefaultTransport
	http.DefaultTransport = trial.fake
	defer func() { http.DefaultTransport = original }()
	var out bytes.Buffer
	args := append([]string{"run", "--pack", trial.pack, "--pin", trial.pin, "--balance-usd", "5", "--allow-network"}, extra...)
	err := command(context.Background(), args, &out)
	return out.String(), err
}

func (trial *trial) report() (string, error) {
	var out bytes.Buffer
	err := command(context.Background(), []string{"report", "--pack", trial.pack, "--pin", trial.pin}, &out)
	return out.String(), err
}

func (trial *trial) wantReport(pass bool, lines ...string) {
	trial.t.Helper()
	got, err := trial.report()
	if (err == nil) != pass || strings.Contains(got, "NOT A PASS") == pass {
		trial.t.Errorf("report error = %v, want pass = %v:\n%s", err, pass, got)
	}
	got += fmt.Sprint(err)
	for _, line := range lines {
		if !regexp.MustCompile(line).MatchString(got) {
			trial.t.Errorf("report does not match %q:\n%s", line, got)
		}
	}
}

func (trial *trial) ledger() benchmark.Snapshot {
	trial.t.Helper()
	m, err := benchmark.LoadManifest(filepath.Join(trial.pack, planFile), trial.pin, time.Now())
	if err != nil {
		trial.t.Fatal(err)
	}
	ledger, err := openLedger(m)
	if err != nil {
		trial.t.Fatal(err)
	}
	status, err := ledger.Status(context.Background())
	if err != nil {
		trial.t.Fatal(err)
	}
	return status
}

func TestTrialRecordsAndScoresBothModels(t *testing.T) {
	trial := newTrial(t).mustPlan("1")
	trial.fake.status = http.StatusServiceUnavailable // One passing error, to cover the retry.
	if _, err := trial.run(); err != nil {
		t.Fatal(err)
	}
	// A steady tone has no pause, so where it is cut depends on the ffmpeg version.
	pieces := trial.fake.sent["gpt-transcribe"]
	if trial.fake.sent["whisper-1"] != 3 || pieces < 6 {
		t.Fatalf("requests = %v, want 2 whole recordings with 1 retry, and at least 5 pieces and 1 piece", trial.fake.sent)
	}

	// Each reservation is for the audio in that one request, in started minutes.
	// A 15-second piece of the 74-second recording reserves one, not two. What is
	// settled is the real length.
	reserved, settled := map[string]int{}, map[int64]int{}
	for _, reservation := range trial.ledger().Reservations {
		model, _, _ := strings.Cut(reservation.OpID, ".")
		reserved[fmt.Sprintf("%s %d", model, reservation.ReservedMicro)]++
		settled[reservation.ActualMicro]++
	}
	if got := fmt.Sprint(reserved); got != fmt.Sprintf("map[gpt-transcribe 4500:%d whisper-1 12000:2 whisper-1 6000:1]", pieces) {
		t.Errorf("reserved %s", got)
	}
	if settled[7400]+settled[7500] != 2 { // 74 or 75 whole seconds of whisper-1, twice.
		t.Errorf("settled amounts = %v", settled)
	}

	trial.wantReport(true,
		// The fake times only 2 seconds, which leaves the rest unaccounted for.
		`whisper-1 A1 repeat 1: hidden omission`,
		`whisper-1 +2 completed, 2 problems  words 100\.0 .* \$0\.006\d per audio minute`,
		`of which \$0\.007[45] for retries`,
		// The fake says the words once per piece, so the long recording is all wrong.
		`gpt-transcribe +2 completed, 0 problems  words 50\.0 .* \$0\.004\d per audio minute`,
		`of which \$0\.0000 for retries`,
		`Neither model names itself`, `usage of the trial key`,
	)

	if _, err := trial.run(); err != nil || len(trial.fake.sent) != 0 {
		t.Errorf("a second run sent %v, error %v; finished answers must not be paid for twice", trial.fake.sent, err)
	}
}

func TestTrialSendsNothingItMayNotPayFor(t *testing.T) {
	for name, test := range map[string]struct {
		capUSD string
		want   string
		extra  []string
	}{
		"no --allow-network": {"1", benchmark.ErrNetworkDisabled.Error(), []string{"--allow-network=false"}},
		"over the cap":       {"0.001", benchmark.ErrOverCap.Error(), nil},
		"low balance":        {"1", benchmark.ErrInsufficientBalance.Error(), []string{"--balance-usd", "0.001"}},
		"wrong pin":          {"1", "pin", []string{"--pin", strings.Repeat("0", 64)}},
		"another ledger":     {"1", "not defined: -ledger", []string{"--ledger", "elsewhere"}},
	} {
		t.Run(name, func(t *testing.T) {
			trial := newTrial(t).mustPlan(test.capUSD)
			_, err := trial.run(test.extra...)
			if err == nil || !strings.Contains(err.Error(), test.want) || len(trial.fake.sent) != 0 {
				t.Errorf("sent %v, error %v; want %q and nothing sent", trial.fake.sent, err, test.want)
			}
		})
	}
}

// A copy of the pack has the same pin, so it has the same budget.
func TestACopiedPackSharesTheCap(t *testing.T) {
	trial := newTrial(t).mustPlan("0.06")
	if _, err := trial.run(); err != nil {
		t.Fatal(err)
	}
	spent := trial.ledger().CommittedMicro
	copied := t.TempDir()
	if err := os.CopyFS(copied, os.DirFS(trial.pack)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(copied, "recorded")); err != nil {
		t.Fatal(err)
	}
	trial.pack = copied
	if _, err := trial.run(); err != nil {
		t.Fatal(err)
	}
	if status := trial.ledger(); status.CommittedMicro != 2*spent || status.CapMicro != 60_000 {
		t.Errorf("committed %d of %d, want both runs, 2 times %d", status.CommittedMicro, status.CapMicro, spent)
	}
}

func TestPlanRefusesRecordingsThatAreNotWhatTheySay(t *testing.T) {
	playlist := func(text string) func(*trial) {
		return func(trial *trial) {
			trial.write("a.wav", text)
			trial.describe(74, true)
		}
	}
	for name, test := range map[string]struct {
		change func(*trial)
		want   string
	}{
		"another length":   {func(trial *trial) { trial.describe(76, true) }, "lasts 74.0 seconds"},
		"swapped content":  {func(trial *trial) { trial.write("a.wav", "something else") }, "SHA-256 differs"},
		"concat script":    {playlist("ffconcat version 1.0\nfile b.wav\n"), "not on whitelist"},
		"HLS playlist":     {playlist("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nb.wav\n#EXT-X-ENDLIST\n"), "not a plain audio file"},
		"internet address": {playlist("#EXTM3U\n#EXTINF:10,\nhttps://example.invalid/a.ts\n#EXT-X-ENDLIST\n"), "not a plain audio file"},
	} {
		t.Run(name, func(t *testing.T) {
			trial := newTrial(t)
			test.change(trial)
			if err := trial.plan("1"); err == nil || !strings.Contains(err.Error(), test.want) || trial.pin != "" {
				t.Errorf("error = %v, want %q and no plan", err, test.want)
			}
		})
	}

	trial := newTrial(t).mustPlan("1")
	trial.write("a.wav", "changed after planning")
	if _, err := trial.run(); !errors.Is(err, benchmark.ErrSampleFingerprint) || len(trial.fake.sent) != 0 {
		t.Errorf("after planning: sent %v, error %v", trial.fake.sent, err)
	}
}

func TestOnlyFinishedAnswersOfThisPlanCount(t *testing.T) {
	trial := newTrial(t).mustPlan("1")
	trial.fake.status = http.StatusUnauthorized
	out, err := trial.run()
	if err == nil || fmt.Sprint(trial.fake.sent) != "map[whisper-1:1]" {
		t.Fatalf("wrong key: sent %v, error %v; want one request and a stop", trial.fake.sent, err)
	}
	if text := out + err.Error(); strings.Contains(text, "sk-secret") || !strings.Contains(text, "status 401, code invalid_api_key, type invalid_request_error") {
		t.Errorf("wrong key printed %q", text)
	}
	trial.wantReport(false, "whisper-1 A1 repeat 1 has no completed answer")

	// The failed recording is sent again, and its first request still counts.
	if _, err := trial.run(); err != nil || trial.fake.sent["whisper-1"] != 2 {
		t.Fatalf("second run: sent %v, error %v", trial.fake.sent, err)
	}
	trial.wantReport(true, `of which \$0\.007[45] for retries`)

	// An answer that changed after it was recorded is not evidence.
	path := filepath.Join(trial.pack, "recorded", "gpt-transcribe", "A2", "r1-a1.json")
	answer, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(answer, []byte("hafa"), []byte("HAFA"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	trial.wantReport(false, "gpt-transcribe A2 repeat 1 has no completed answer")
	if _, err := trial.run(); err != nil || fmt.Sprint(trial.fake.sent) != "map[gpt-transcribe:1]" {
		t.Errorf("changed answer: sent %v, error %v; want only that one again", trial.fake.sent, err)
	}

	// A new plan starts over, and an old pin no longer fits.
	old := trial.pin
	trial.describe(74, false)
	trial.mustPlan("2")
	if trial.pin == old {
		t.Fatal("a different plan has the same pin")
	}
	if _, err := trial.run(); err != nil || trial.fake.sent["whisper-1"] != 2 || trial.fake.sent["gpt-transcribe"] < 6 {
		t.Errorf("new plan: sent %v, error %v; want everything again", trial.fake.sent, err)
	}
	trial.wantReport(false, "reference for A1 was not checked by a person")
	trial.pin = old
	trial.wantReport(false, "plan does not match")
}

func TestTheAppsKeyNeedsItsOwnFlag(t *testing.T) {
	trial := newTrial(t).mustPlan("1")
	t.Setenv(appKeyVariable, "same")
	t.Setenv(trialKeyVariable, "same")
	if _, err := trial.run(); err == nil || !strings.Contains(err.Error(), "--use-app-key") || len(trial.fake.sent) != 0 {
		t.Errorf("sent %v, error %v; want a refusal that names the flag", trial.fake.sent, err)
	}
	t.Setenv(trialKeyVariable, "")
	if _, err := trial.run("--use-app-key"); err != nil {
		t.Fatal(err)
	}
	trial.wantReport(true, "also includes the app's other usage")

	var receipts int
	for _, pattern := range []string{"*/*/r1-receipt.json", "*/*/r1-a1.json"} {
		files, _ := filepath.Glob(filepath.Join(trial.pack, "recorded", pattern))
		for _, file := range files {
			raw, _ := os.ReadFile(file)
			if !json.Valid(raw) || bytes.Contains(raw, []byte("same")) {
				t.Errorf("%s is invalid or holds the key", file)
			}
			receipts++
		}
	}
	if receipts != 8 {
		t.Errorf("found %d files, want an answer and a receipt for each of 4 recordings", receipts)
	}
}
