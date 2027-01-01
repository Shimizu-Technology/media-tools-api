package main

import (
	"bytes"
	"context"
	"encoding/json"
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

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark"
)

// fakeOpenAI stands in for the network. It never opens a connection.
type fakeOpenAI struct {
	mu     sync.Mutex
	status int // Answer the first request with this error.
	sent   map[string]int
}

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
		status, f.status, answer = f.status, 0, `{"error":{"message":"no"}}`
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
}

// newPack makes a pack with tones of 39 and 10 seconds, planned under the given
// cap. Every group needs a held-out recording.
func newPack(t *testing.T, capUSD string) (pack, trialPin, scorePin string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	pack = t.TempDir()
	for name, seconds := range map[string]string{"a.wav": "39", "b.wav": "10"} {
		if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration="+seconds, "-ar", "16000", filepath.Join(pack, name)).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(pack, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sample := func(code, file, split string, seconds int) string {
		write(file+".json", fmt.Sprintf(`{"sample":%q,"checked":false,"duration_sec":%d,"speakers":1,"excerpts":[{"start":0,"end":%d,"speaker":"S1","text":"hafa adai"}],"entities":[]}`, code, seconds, seconds))
		return fmt.Sprintf(`{"code":%q,"workflow":"memo","cohort":"clear","group":"tone","split":%q,"path":"%s.wav","duration_sec":%d,
			"language":"en","format":"wav","approved":true,"reference":"%s.json"}`, code, split, file, seconds, file)
	}
	write("manifest.json", fmt.Sprintf(`{"schema":1,"seed":1,"scoring":{"weights":{"words":30,"names_numbers":15,"reliability":20,
		"speed":15,"speakers":10,"timing":5,"cost":5},"timing_tolerance_sec":2,"speed_targets":[{"minutes":1,"seconds":10}]},
		"samples":[%s,%s]}`, sample("A1", "a", "dev", 39), sample("A2", "b", "heldout", 10)))
	var out bytes.Buffer
	if err := command(context.Background(), []string{"plan", "--pack", pack, "--approval-ref", "test", "--cap-usd", capUSD, "--repeats", "1"}, &out); err != nil {
		t.Fatal(err)
	}
	pins := regexp.MustCompile(`pin (\w{64})`).FindAllStringSubmatch(out.String(), -1)
	if len(pins) != 2 {
		t.Fatalf("plan printed %q", out.String())
	}
	return pack, pins[1][1], pins[0][1]
}

func runTrial(t *testing.T, fake *fakeOpenAI, pack, pin, ledger string, extra ...string) (string, error) {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv(trialKeyVariable, "fake-key-for-tests")
	fake.sent = map[string]int{}
	original := http.DefaultTransport
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = original }()
	var out bytes.Buffer
	args := append([]string{"run", "--pack", pack, "--pin", pin, "--ledger", ledger, "--balance-usd", "5"}, extra...)
	err := command(context.Background(), args, &out)
	return out.String(), err
}

func TestTrialRecordsAndScoresBothModels(t *testing.T) {
	pack, pin, scorePin := newPack(t, "1")
	ledger := t.TempDir()
	// One passing error, so the retry is covered too.
	fake := &fakeOpenAI{status: http.StatusServiceUnavailable}
	out, err := runTrial(t, fake, pack, pin, ledger, "--allow-network")
	if err != nil {
		t.Fatal(err)
	}
	if fake.sent["whisper-1"] != 3 || fake.sent["gpt-transcribe"] != 4 {
		t.Fatalf("requests = %v, want 2 whole recordings with 1 retry, and 3 pieces and 1 piece", fake.sent)
	}
	// 39 + 39 + 10 s at $0.006 a minute and 49 s at $0.0045, rounded up a little.
	if !regexp.MustCompile(`spent about \$0\.012[5-8] `).MatchString(out) {
		t.Errorf("spending line is wrong: %q", out)
	}

	var answer benchmark.AttemptOutput
	raw, err := os.ReadFile(filepath.Join(pack, "recorded", "gpt-transcribe", "A1", "r1-a1.json"))
	if err != nil || json.Unmarshal(raw, &answer) != nil {
		t.Fatalf("answer: %v %s", err, raw)
	}
	if len(answer.Segments) != 3 || answer.Segments[2].End < 38.5 || answer.ActualModel != "" {
		t.Errorf("answer = %+v, want three timed pieces and no claimed model", answer)
	}

	var scores bytes.Buffer
	if err := command(context.Background(), []string{"report", "--pack", pack, "--pin", scorePin}, &scores); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		// The fake times only 2 seconds, which leaves the rest unaccounted for.
		`whisper-1 A1 repeat 1: hidden omission`,
		`whisper-1 +2 completed, 2 problems  words 100\.0 .* \$0\.0060 per audio minute`,
		// The fake says the words once per piece, so 3 pieces give 2 extra copies.
		`gpt-transcribe +2 completed, 0 problems  words 50\.0 .* \$0\.004\d per audio minute`,
	} {
		if !regexp.MustCompile(line).MatchString(scores.String()) {
			t.Errorf("report does not match %q:\n%s", line, scores.String())
		}
	}

	if _, err := runTrial(t, fake, pack, pin, ledger, "--allow-network"); err != nil || len(fake.sent) != 0 {
		t.Errorf("a second run sent %v, error %v; recorded answers must not be paid for twice", fake.sent, err)
	}
}

func TestTrialSendsNothingItMayNotPayFor(t *testing.T) {
	for name, test := range map[string]struct {
		capUSD, want string
		extra        []string
	}{
		"no --allow-network": {"1", benchmark.ErrNetworkDisabled.Error(), nil},
		"over the cap":       {"0.001", benchmark.ErrOverCap.Error(), []string{"--allow-network"}},
		"low balance":        {"1", benchmark.ErrInsufficientBalance.Error(), []string{"--allow-network", "--balance-usd", "0.001"}},
		"wrong pin":          {"1", "pin", []string{"--allow-network", "--pin", strings.Repeat("0", 64)}},
	} {
		t.Run(name, func(t *testing.T) {
			pack, pin, _ := newPack(t, test.capUSD)
			fake := &fakeOpenAI{}
			_, err := runTrial(t, fake, pack, pin, t.TempDir(), test.extra...)
			if err == nil || !strings.Contains(err.Error(), test.want) || len(fake.sent) != 0 {
				t.Errorf("sent %v, error %v; want %q and nothing sent", fake.sent, err, test.want)
			}
		})
	}
}

func TestTrialStopsAtAWrongKeyAndRefusesTheAppsKey(t *testing.T) {
	pack, pin, _ := newPack(t, "1")
	fake := &fakeOpenAI{status: http.StatusUnauthorized}
	if _, err := runTrial(t, fake, pack, pin, t.TempDir(), "--allow-network"); err == nil || fmt.Sprint(fake.sent) != "map[whisper-1:1]" {
		t.Errorf("sent %v, error %v; want one request and a stop", fake.sent, err)
	}
	t.Setenv("OPENAI_API_KEY", "same")
	t.Setenv(trialKeyVariable, "same")
	if err := command(context.Background(), []string{"run", "--pack", pack}, io.Discard); err == nil || !strings.Contains(err.Error(), "not the app's key") {
		t.Errorf("error = %v, want a refusal of the app's key", err)
	}
}
