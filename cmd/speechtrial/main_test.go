package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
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
	mu      sync.Mutex
	status  int // Answer the first request with this error.
	sent    map[string]int
	words   func(call int) string          // The answers of gpt-transcribe, if it is set.
	names   string                         // One answer claims to come from this model.
	namedBy string                         // It answers a request for this model.
	adds    map[string]string              // Extra words in every answer, by model.
	first   func() (*http.Response, error) // Replaces the first answer.
}

const secretMessage = "Incorrect API key provided: sk-secret"

func (f *fakeOpenAI) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	model := "whisper-1"
	answer := `{"text":"hafa adai","language":"english","segments":[{"start":0,"end":2,"text":"hafa adai"}]}`
	if bytes.Contains(body, []byte("gpt-transcribe")) {
		// OpenAI's own example reports token usage, which has no price.
		model, answer = "gpt-transcribe", `{"text":"hafa adai","usage":{"type":"tokens","input_tokens":14,"output_tokens":45,"total_tokens":59}}`
	}
	answer = strings.ReplaceAll(answer, "hafa adai", "hafa adai"+f.adds[model])
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent[model]++
	if first := f.first; first != nil {
		f.first = nil
		return first()
	}
	if f.names != "" {
		name := model
		if model == f.namedBy && (model == "whisper-1" || f.sent[model] == 5) { // Not the first piece, whose name is right.
			name = f.names
		}
		answer = fmt.Sprintf(`{"text":"hafa adai","model":%q}`, name)
	}
	if f.words != nil && model == "gpt-transcribe" {
		answer = fmt.Sprintf(`{"text":%q}`, f.words(f.sent[model]))
	}
	status := http.StatusOK
	if f.status != 0 {
		status, f.status = f.status, 0
		answer = `{"error":{"message":"` + secretMessage + `","type":"invalid_request_error","code":"invalid_api_key"}}`
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
}

// trial is a pack with tones of 74 and 10 seconds. Every group needs a held-out
// recording. These two stand for the nine recordings that the repository
// generates. The spending record goes to a temporary home directory.
type trial struct {
	t                    *testing.T
	pack, pin, generated string
	approval             string
	fake                 *fakeOpenAI
}

func newTrial(t *testing.T) *trial {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	home, generated := t.TempDir(), t.TempDir()
	realHome, realGenerate := homeDir, generatePack
	t.Cleanup(func() { homeDir, generatePack = realHome, realGenerate })
	homeDir = func() (string, error) { return home, nil }
	generatePack = func(_ context.Context, dir string) error { return os.CopyFS(dir, os.DirFS(generated)) }
	t.Setenv(appKeyVariable, "")
	t.Setenv(trialKeyVariable, "fake-key-for-tests")
	trial := &trial{t: t, pack: t.TempDir(), generated: generated, approval: "the owner said yes", fake: &fakeOpenAI{}}
	for name, seconds := range map[string]string{"a.wav": "74", "b.wav": "10"} {
		if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration="+seconds, "-ar", "16000", filepath.Join(trial.pack, name)).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	trial.describe(74, true)
	if err := os.CopyFS(generated, os.DirFS(trial.pack)); err != nil {
		t.Fatal(err)
	}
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
		reference, _, err := benchmark.DigestFile(filepath.Join(trial.pack, file+".json"))
		if err != nil {
			trial.t.Fatal(err)
		}
		return fmt.Sprintf(`{"code":%q,"workflow":"memo","cohort":"clear","group":"tone","split":%q,"path":"%s.wav","duration_sec":%d,
			"sha256":%q,"language":"en","format":"wav","approved":true,"reference":"%s.json","reference_sha256":%q}`,
			code, split, file, seconds, digest, file, reference)
	}
	trial.write("manifest.json", fmt.Sprintf(`{"schema":1,"seed":1,"scoring":{"weights":{"words":30,"names_numbers":15,"reliability":20,
		"speed":15,"speakers":10,"timing":5,"cost":5},"timing_tolerance_sec":2,"speed_targets":[{"minutes":1,"seconds":10}]},
		"samples":[%s,%s]}`, sample("A1", "a", "dev", firstSeconds), sample("A2", "b", "heldout", 10)))
}

func (trial *trial) plan(capUSD string) error {
	trial.t.Helper()
	var out bytes.Buffer
	err := command(context.Background(), []string{"plan", "--pack", trial.pack, "--approval-ref", trial.approval, "--cap-usd", capUSD, "--repeats", "1"}, &out)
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
	ledger, err := openLedger()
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
		`answers do not name the model`, `usage of the trial key`,
	)

	if _, err := trial.run(); err != nil || len(trial.fake.sent) != 0 {
		t.Errorf("a second run sent %v, error %v; finished answers must not be paid for twice", trial.fake.sent, err)
	}
}

// The wider request about a blank piece is paid for like any other.
func TestTheWiderRequestCountsTowardTheCap(t *testing.T) {
	trial := newTrial(t).mustPlan("1")
	trial.fake.words = func(call int) string {
		if call == 1 {
			return "" // One of the pieces of the first recording.
		}
		return "hafa adai yan maolek"
	}
	if _, err := trial.run(); err != nil {
		t.Fatal(err)
	}
	requests, settled, longest := 0, int64(0), int64(0)
	for _, reservation := range trial.ledger().Reservations {
		if strings.HasPrefix(reservation.OpID, "gpt-transcribe.A1.") {
			requests++
			settled += reservation.ActualMicro
			longest = max(longest, reservation.ActualMicro)
		}
	}
	// The first recording lasts 74 seconds. At $0.0045 a minute, a second costs 75.
	if all := trial.fake.sent["gpt-transcribe"]; requests != all-1 || settled < (74+19)*75 || settled > (74+29+10)*75 || longest <= 15*75 {
		t.Errorf("%d of %d requests on record, %d settled, the largest %d; want one wider request on top of the pieces", requests, all, settled, longest)
	}
	data, err := os.ReadFile(filepath.Join(trial.pack, "recorded", "gpt-transcribe", "A1", "r1-a1.json"))
	if err != nil || !strings.Contains(string(data), fmt.Sprintf(`"cost_micro_usd": %d,`, settled)) {
		t.Errorf("the result has another cost than the %d on record: %v %.300s", settled, err, data)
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

func TestStep1HasOneBudget(t *testing.T) {
	trial := newTrial(t).mustPlan("0.04")
	first := trial.pin
	if _, err := trial.run(); err != nil {
		t.Fatal(err)
	}
	spent := trial.ledger().CommittedMicro

	// A new plan starts over, but it continues with what is left, whatever
	// approval text is typed.
	replan := func() {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(trial.pack, "recorded")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second))) // Plans are ordered by the second.
		trial.approval += "."
		trial.mustPlan("0.04")
	}
	replan()
	if _, err := trial.run(); err != nil || trial.pin == first {
		t.Fatalf("second plan: %v", err)
	}
	if got := trial.ledger().CommittedMicro; got != 2*spent {
		t.Errorf("committed %d, want both plans, 2 times %d", got, spent)
	}
	trial.wantReport(true, fmt.Sprintf(`over all plans: \$%.4f of \$0\.04`, float64(2*spent)/1e6))
	replan()
	if _, err := trial.run(); !errors.Is(err, benchmark.ErrOverCap) || len(trial.fake.sent) != 0 {
		t.Errorf("third plan: sent %v, error %v; want the shared cap to stop it", trial.fake.sent, err)
	}

	// The text is still on record.
	home, err := homeDir()
	if err != nil {
		t.Fatal(err)
	}
	journal, err := os.ReadFile(filepath.Join(home, ".media-tools-speech-trial", "speech-step1.ledger.jsonl"))
	if err != nil || !bytes.Contains(journal, []byte(`"the owner said yes."`)) {
		t.Errorf("the spending record does not hold the approval text, %v", err)
	}

	// Nor can a higher cap be planned.
	trial.mustPlan("2")
	if _, err := trial.run(); !errors.Is(err, benchmark.ErrCapMismatch) || len(trial.fake.sent) != 0 {
		t.Errorf("higher cap: sent %v, error %v", trial.fake.sent, err)
	}
}

func TestTheSpendingRecordIgnoresTheEnvironment(t *testing.T) {
	want, err := homeDir()
	if err != nil || want == "" {
		t.Fatalf("home = %q, %v", want, err)
	}
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "USER"} {
		t.Setenv(name, t.TempDir())
	}
	if got, err := homeDir(); err != nil || got != want {
		t.Errorf("home moved from %q to %q, %v", want, got, err)
	}
}

func TestStep1AllowsOnlyTheGeneratedRecordingsAndTwoDollars(t *testing.T) {
	tone := func(trial *trial, name, frequency, seconds string) {
		if out, err := exec.Command("ffmpeg", "-y", "-v", "error", "-f", "lavfi", "-i", "sine=frequency="+frequency+":duration="+seconds, "-ar", "16000",
			filepath.Join(trial.pack, name)).CombinedOutput(); err != nil {
			trial.t.Fatalf("%v: %s", err, out)
		}
	}
	replace := func(trial *trial, name, old, text string) {
		raw, err := os.ReadFile(filepath.Join(trial.pack, name))
		if err != nil || !bytes.Contains(raw, []byte(old)) {
			trial.t.Fatalf("%s has no %q, %v", name, old, err)
		}
		trial.write(name, strings.Replace(string(raw), old, text, 1))
	}
	for name, test := range map[string]struct {
		capUSD string
		change func(*trial)
		want   string
	}{
		"cap above $2": {"2.01", func(*trial) {}, "at most $2.00"},
		"another recording": {"1", func(trial *trial) {
			tone(trial, "a.wav", "500", "74")
			trial.describe(74, true)
		}, "A1 is not the one this repository generates"},
		"one more recording": {"1", func(trial *trial) {
			raw, err := os.ReadFile(filepath.Join(trial.pack, "b.json"))
			if err != nil {
				trial.t.Fatal(err)
			}
			tone(trial, "c.wav", "500", "10")
			trial.write("c.json", strings.Replace(string(raw), "A2", "A3", 1))
			replace(trial, "manifest.json", `"samples":[`, `"samples":[{"code":"A3","workflow":"memo","cohort":"clear","group":"tone","split":"dev",
				"path":"c.wav","duration_sec":10,"language":"en","format":"wav","approved":true,"reference":"c.json"},`)
		}, "allows only the 2 generated recordings, and this pack has 3"},
		"another text": {"1", func(trial *trial) { replace(trial, "a.json", "hafa adai", "buenas") }, "does not have the generated text"},
	} {
		t.Run(name, func(t *testing.T) {
			trial := newTrial(t)
			test.change(trial)
			if err := trial.plan(test.capUSD); err == nil || !strings.Contains(err.Error(), test.want) || trial.pin != "" {
				t.Errorf("error = %v, want %q and no plan", err, test.want)
			}
		})
	}

	// A plan written by hand skips those checks, so run repeats them.
	trial := newTrial(t).mustPlan("2")
	replace(trial, planFile, `"cap_micro_usd": 2000000`, `"cap_micro_usd": 9000000`)
	pin, _, err := benchmark.DigestFile(filepath.Join(trial.pack, planFile))
	if err != nil {
		t.Fatal(err)
	}
	trial.pin = pin
	if _, err := trial.run(); err == nil || !strings.Contains(err.Error(), "at most $2.00") || len(trial.fake.sent) != 0 {
		t.Errorf("hand-written plan: sent %v, error %v", trial.fake.sent, err)
	}

	// A reviewer may correct times.
	trial = newTrial(t)
	replace(trial, "a.json", `"start":0`, `"start":0.5`)
	trial.mustPlan("2")
}

func TestAnotherModelStopsTheRun(t *testing.T) {
	for model, want := range map[string]string{"whisper-1": "map[whisper-1:1]", "gpt-transcribe": `^map\[gpt-transcribe:[5-7] whisper-1:1\]$`} {
		t.Run(model, func(t *testing.T) {
			trial := newTrial(t).mustPlan("1")
			trial.fake.names, trial.fake.namedBy = "sk-secret-model", model
			out, err := trial.run()
			// Up to two other pieces may have been sent at the same time.
			if sent := fmt.Sprint(trial.fake.sent); err == nil || !strings.Contains(err.Error(), "another model") ||
				sent != want && !regexp.MustCompile(want).MatchString(sent) {
				t.Fatalf("sent %v, error %v; want a stop", trial.fake.sent, err)
			}
			if status := trial.ledger(); model == "whisper-1" &&
				(len(status.Reservations) != 1 || status.Reservations[0].State != benchmark.StateAmbiguous || status.CommittedMicro != 12_000) {
				t.Errorf("ledger = %+v, want the full reservation of the one request kept", status)
			}
			trial.wantReport(false, model+" A1 repeat 1 has no completed answer")
			report, _ := trial.report()
			saved := out + err.Error() + report
			home, _ := homeDir()
			for _, dir := range []string{trial.pack, home} {
				if err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
					if err != nil || entry.IsDir() {
						return err
					}
					raw, err := os.ReadFile(path)
					saved += string(raw)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(saved, "sk-secret") {
				t.Error("the other model's name was printed or saved")
			}
		})
	}
}

func TestSeriousErrorsFailOnlyTheNewModel(t *testing.T) {
	for model, pass := range map[string]bool{"whisper-1": true, "gpt-transcribe": false} {
		t.Run(model, func(t *testing.T) {
			trial := newTrial(t).mustPlan("1")
			trial.fake.adds = map[string]string{model: " 500"}
			if _, err := trial.run(); err != nil {
				t.Fatal(err)
			}
			lines := []string{model + ` A1 repeat 1: fabricated figure`, `whisper-1 +2 completed`, `gpt-transcribe +2 completed`}
			if !pass {
				lines = append(lines, `gpt-transcribe has \d+ problems, listed above`)
			}
			trial.wantReport(pass, lines...)
		})
	}
}

func TestAModelWithoutResultsFailsTheReport(t *testing.T) {
	trial := newTrial(t).mustPlan("1")
	if _, err := trial.run(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(trial.pack, "recorded", "whisper-1")); err != nil {
		t.Fatal(err)
	}
	trial.wantReport(false, "whisper-1 has no scored results")
}

func TestErrorsNeverRepeatTheProvider(t *testing.T) {
	answer := func(status int, body, location string) func() (*http.Response, error) {
		return func() (*http.Response, error) {
			log.Printf("Unsolicited response starting with %q", "sk-secret")
			return &http.Response{StatusCode: status, Header: http.Header{"Location": {location}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
	}
	for name, test := range map[string]struct {
		first func() (*http.Response, error)
		want  string
	}{
		"redirect":       {answer(307, "", "https://sk-secret.example/v1"), "redirects are refused"},
		"own error name": {answer(400, `{"error":{"type":"sk_secret","code":"sk_secret"}}`, ""), "status 400, code unknown, type unknown"},
		"odd answer":     {answer(200, `{"text":{"sk-secret":1}}`, ""), "no usable answer"},
		"odd number":     {answer(200, `{"text":"a","language":5550123}`, ""), "no usable answer"},
		"odd connection": {func() (*http.Response, error) { return nil, errors.New("malformed response: sk-secret") }, "no usable answer"},
	} {
		t.Run(name, func(t *testing.T) {
			trial := newTrial(t).mustPlan("1")
			var logs bytes.Buffer
			original := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(original)
			trial.fake.first = test.first
			out, err := trial.run()
			if err == nil || !strings.Contains(err.Error(), test.want) || fmt.Sprint(trial.fake.sent) != "map[whisper-1:1]" {
				t.Fatalf("sent %v, error %v; want %q after one request", trial.fake.sent, err, test.want)
			}
			for _, secret := range []string{"sk-secret", "sk_secret", "5550123"} {
				if strings.Contains(out+err.Error()+logs.String(), secret) {
					t.Errorf("printed %q %q %q", out, err, logs.String())
				}
			}
		})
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
	trial.mustPlan("1")
	if trial.pin == old {
		t.Fatal("a different plan has the same pin")
	}
	if _, err := trial.run(); err != nil || trial.fake.sent["whisper-1"] != 2 || trial.fake.sent["gpt-transcribe"] < 6 {
		t.Errorf("new plan: sent %v, error %v; want everything again", trial.fake.sent, err)
	}
	trial.wantReport(false, "reference for A1 was not checked by a person", `whisper-1 +2 completed.* words 100\.0`, `gpt-transcribe +2 completed.* words 50\.0`)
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
