// speechtrial compares whisper-1 with gpt-transcribe on approved recordings,
// through the same code the server uses, inside a hard spending cap.
//
//	speechtrial plan --pack <dir> --approval-ref <text> --cap-usd 2
//	speechtrial run  --pack <dir> --pin <sha256> --balance-usd 5 --allow-network
//	speechtrial report --pack <dir> --pin <sha256>
//
// plan sends nothing. It writes trial.json and score.json and prints a pin for
// each, the minutes and the cost.
//
// run sends audio to OpenAI and costs money. It needs the key in
// OPENAI_TRIAL_API_KEY. The cap covers one plan, and a new plan starts a new
// cap, so set a hard monthly limit on that key in the OpenAI dashboard as well.
// Each answer is recorded in the pack.
//
// report sends nothing. It scores the recorded answers with the pin of
// score.json. mtbench leaves these runs out of its own summary, because OpenAI's
// answers do not name the model that ran. Use mtbench show to read the words.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
)

const (
	trialKeyVariable = "OPENAI_TRIAL_API_KEY"
	stepName         = "speech"
	pieceConcurrency = 3 // The worker's default for one recording.
	attempts         = 3 // The same number as the server.
	whisperChunk     = 60.0
	whisperWhole     = 90.0 // The worker sends anything shorter in one request.
)

// List prices in millionths of a dollar per minute, read on January 1, 2027.
// https://developers.openai.com/api/docs/pricing
var prices = map[string]int64{"whisper-1": 6000, audio.GPTTranscribe: 4500}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := command(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "speechtrial:", err)
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("use plan, run or report")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	pack := flags.String("pack", "", "directory with manifest.json, samples and references")
	approval := flags.String("approval-ref", "", "where the owner approved this trial")
	capUSD := flags.Float64("cap-usd", 0, "hard cap for the whole trial")
	repeats := flags.Int("repeats", 3, "times each recording is sent to each model")
	pin := flags.String("pin", "", "the pin that plan printed: of trial.json for run, of score.json for report")
	balance := flags.Float64("balance-usd", 0, "prepaid balance shown in the OpenAI dashboard")
	network := flags.Bool("allow-network", false, "really send audio and spend money")
	ledger := flags.String("ledger", "", "private directory for the spending record (default: in your user config directory)")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	switch args[0] {
	case "plan":
		return plan(*pack, *approval, *capUSD, *repeats, out)
	case "report":
		return report(*pack, *pin, out)
	case "run":
		key := os.Getenv(trialKeyVariable)
		if key == "" || key == os.Getenv("OPENAI_API_KEY") {
			return fmt.Errorf("%s must hold a key made for this trial, not the app's key", trialKeyVariable)
		}
		if *ledger == "" {
			config, err := os.UserConfigDir()
			if err != nil {
				return err
			}
			*ledger = filepath.Join(config, "media-tools-speech-trial")
		}
		if err := os.MkdirAll(*ledger, 0o700); err != nil {
			return err
		}
		return run(ctx, *pack, *pin, *ledger, key, micro(*balance), *network, out)
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func micro(usd float64) int64 { return int64(math.Round(usd * 1e6)) }

// plan turns a sample pack into two manifests: trial.json allows the live run,
// and score.json lets mtbench replay what it recorded.
func plan(pack, approval string, capUSD float64, repeats int, out io.Writer) error {
	raw, err := os.ReadFile(filepath.Join(pack, "manifest.json"))
	if err != nil {
		return err
	}
	var m benchmark.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	now := time.Now().UTC()
	m.TrialID, m.Revision, m.ApprovalRef = "speech-switch-"+now.Format("20060102-150405"), 1, approval
	m.Evidence, m.ExpiresAt = benchmark.EvidenceLive, now.Add(7*24*time.Hour).Truncate(time.Second)
	m.Repeats, m.MaxAttempts = repeats, attempts
	m.Budget = benchmark.Budget{CapMicroUSD: micro(capUSD), Currency: "USD", LeaseSeconds: 600}

	m.Candidates = nil
	var ids []string
	zero := int64(0)
	for _, model := range []string{"whisper-1", audio.GPTTranscribe} {
		price := prices[model]
		ids = append(ids, model)
		m.Candidates = append(m.Candidates, benchmark.Candidate{
			ID: model, Kind: "speech", Provider: "openai", Model: model, Version: model,
			Preprocess: "64k mono 16 kHz mp3", Outputs: "recorded/" + model,
			Capabilities: benchmark.Capabilities{Timestamps: true},
			Steps: []benchmark.Step{{Name: stepName, Host: "api.openai.com", Pricing: benchmark.Pricing{
				PerAudioMinuteMicroUSD: &price, PerRequestMicroUSD: &zero, PerMBEgressMicroUSD: &zero, PerMBStorageMicroUSD: &zero,
			}}},
		})
	}
	seconds := 0.0
	for i := range m.Samples {
		sample := &m.Samples[i]
		sample.Destinations = ids
		seconds += sample.DurationSec
		// A reviewer may have corrected a reference since the pack was made.
		if sample.SHA256, sample.SizeBytes, err = benchmark.DigestFile(packPath(pack, sample.Path)); err != nil {
			return err
		}
		if sample.ReferenceSHA256, _, err = benchmark.DigestFile(packPath(pack, sample.Reference)); err != nil {
			return err
		}
	}

	for _, file := range []struct{ name, mode, adapter string }{
		{"score.json", benchmark.ModeOffline, benchmark.AdapterFixture}, {"trial.json", benchmark.ModeLive, "openai"},
	} {
		m.Mode = file.mode
		for i := range m.Candidates {
			m.Candidates[i].Adapter = file.adapter
		}
		if err := m.Validate(now); err != nil {
			return err
		}
		encoded, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(pack, file.name), encoded, 0o600); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s pin %s\n", file.name, benchmark.DigestBytes(encoded))
	}
	minutes, cost := seconds/60*float64(repeats), 0.0
	for _, model := range ids {
		cost += minutes * float64(prices[model]) / 1e6
	}
	fmt.Fprintf(out, "%d recordings, %.1f minutes to each model over %d repeats, about $%.2f in total, cap $%.2f\n",
		len(m.Samples), minutes, repeats, cost, capUSD)
	return nil
}

func packPath(pack, relative string) string { return filepath.Join(pack, filepath.Clean(relative)) }

// statedBalance is the balance the operator read from the dashboard, less what
// this trial has settled. OpenAI has no endpoint that reports it.
type statedBalance struct {
	ledger *benchmark.Ledger
	micro  int64
}

func (b statedBalance) Available(ctx context.Context, _ string) (int64, bool, error) {
	status, err := b.ledger.Status(ctx)
	return b.micro - status.SettledMicro, err == nil && b.micro > 0, err
}

func run(ctx context.Context, pack, pin, ledgerDir, key string, balance int64, network bool, out io.Writer) error {
	clock := benchmark.SystemClock{}
	m, err := benchmark.LoadManifest(filepath.Join(pack, "trial.json"), pin, clock.Now())
	if err != nil {
		return err
	}
	codes := m.SampleCodes("all")
	verified, err := m.VerifySamples(codes)
	if err != nil {
		return err
	}
	ledger, err := benchmark.OpenLedger(ledgerDir, m.TrialID, clock)
	if err != nil {
		return err
	}
	if err := ledger.RegisterManifest(ctx, m); err != nil {
		return err
	}
	gate := &benchmark.Gate{
		Manifest: m, Verified: verified, Ledger: ledger, Clock: clock, AllowNetwork: network,
		Balance: statedBalance{ledger, balance},
	}
	// The transcriber uses the default transport. Replacing it means nothing in
	// this process can send a request without a reservation under the cap.
	original := http.DefaultTransport
	http.DefaultTransport = &benchmark.GuardedTransport{Base: original, Clock: clock}
	defer func() { http.DefaultTransport = original }()

	for repeat := 1; repeat <= m.Repeats; repeat++ {
		for _, code := range codes {
			for i := range m.Candidates {
				candidate := &m.Candidates[i]
				sample, _ := m.Sample(code)
				path := m.Resolve(filepath.Join(candidate.Outputs, code, fmt.Sprintf("r%d-a1.json", repeat)))
				if _, err := os.Stat(path); err == nil {
					continue // Recorded by an earlier run.
				}
				answer, runErr := transcribe(ctx, gate, candidate, sample, repeat, key)
				if errors.Is(runErr, benchmark.ErrNetworkDisabled) {
					return runErr
				}
				encoded, err := json.MarshalIndent(answer, "", "  ")
				if err == nil {
					err = errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, encoded, 0o600))
				}
				if err := errors.Join(runErr, err); err != nil {
					// Stop, so that a wrong key or an empty balance does not
					// use up the cap. Running again goes on with the next one.
					return fmt.Errorf("%s, recording %s, repeat %d: %w", candidate.ID, code, repeat, err)
				}
				fmt.Fprintf(out, "%-15s %-8s repeat %d  %.1fs\n", candidate.ID, code, repeat, float64(*answer.ElapsedMs)/1000)
			}
		}
	}
	status, err := ledger.Status(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "spent about $%.4f of $%.2f at list prices; compare it with the key's usage in the OpenAI dashboard\n",
		float64(status.CommittedMicro)/1e6, float64(status.CapMicro)/1e6)
	return nil
}

func transcribe(ctx context.Context, gate *benchmark.Gate, candidate *benchmark.Candidate, sample *benchmark.Sample, repeat int, key string) (benchmark.AttemptOutput, error) {
	output := benchmark.AttemptOutput{Status: benchmark.AttemptFailed, ErrorCategory: "stopped"}
	dir, err := os.MkdirTemp("", "speechtrial-*")
	if err != nil {
		return output, err
	}
	defer os.RemoveAll(dir)

	started := time.Now()
	// The same preparation as transcodeForWhisper in the worker.
	prepared := filepath.Join(dir, "recording.mp3")
	if message, err := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-i", gate.Manifest.Resolve(sample.Path),
		"-map", "0:a:0", "-ac", "1", "-ar", "16000", "-c:a", "libmp3lame", "-b:a", "64k", prepared).CombinedOutput(); err != nil {
		return output, fmt.Errorf("prepare the recording: %w (%s)", err, message)
	}
	transcriber := audio.NewTranscriberWithOptions(key, audio.TranscriberOptions{Model: candidate.Model})
	var pieces []audio.Piece
	if transcriber.TimesByPiece() {
		pieces, err = audio.SplitAtPauses(ctx, prepared)
	} else {
		var cuts []float64
		for cut := whisperChunk; sample.DurationSec >= whisperWhole && cut < sample.DurationSec; cut += whisperChunk {
			cuts = append(cuts, cut)
		}
		pieces, err = audio.SplitAt(ctx, prepared, cuts, sample.DurationSec)
	}
	if err != nil {
		return output, err
	}

	price := *candidate.Steps[0].Pricing.PerAudioMinuteMicroUSD
	cost := int64(0)
	for _, piece := range pieces {
		cost += pieceCost(piece, price)
	}
	result, err := audio.TranscribePieces(ctx, pieces, pieceConcurrency, func(ctx context.Context, piece audio.Piece) (*audio.TranscriptionResult, error) {
		operation := fmt.Sprintf("%s.%s.r%d.at%.2f", candidate.ID, sample.Code, repeat, piece.Start)
		for attempt := 1; ; attempt++ {
			var result *audio.TranscriptionResult
			_, err := gate.Execute(ctx, benchmark.DispatchRequest{
				Candidate: candidate.ID, Step: stepName, Sample: sample.Code, OpID: operation, Attempt: attempt,
			}, func(ctx context.Context) (benchmark.Outcome, error) {
				file, err := os.Open(piece.Path)
				if err != nil {
					return benchmark.Outcome{}, err
				}
				defer file.Close()
				result, err = transcriber.Transcribe(ctx, file, "recording.mp3")
				// An error answer is counted as if it was billed. With no answer
				// at all the gate keeps the full reservation and allows no retry.
				var answered *audio.WhisperAPIError
				return benchmark.Outcome{ActualMicro: pieceCost(piece, price), CostKnown: err == nil || errors.As(err, &answered)}, err
			})
			var refused *audio.WhisperAPIError
			if err == nil || attempt == attempts || !errors.As(err, &refused) || refused.OutOfCredits() ||
				refused.StatusCode != http.StatusTooManyRequests && refused.StatusCode < 500 {
				return result, err
			}
			select {
			case <-time.After(max(refused.RetryAfter, time.Duration(attempt)*time.Second)):
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}
	})
	elapsed := time.Since(started).Milliseconds()
	output.ElapsedMs = &elapsed
	if err != nil {
		output.ErrorCategory = "provider"
		return output, err
	}
	output.Status, output.ErrorCategory, output.CostMicroUSD = benchmark.AttemptCompleted, "", &cost
	// Neither model names itself in its answers. mtbench marks such a run as
	// unverifiable, which is the truth, and still scores it.
	output.ActualModel, output.ActualVersion = result.Model, result.Model
	for _, segment := range result.Segments {
		output.Segments = append(output.Segments, benchmark.Segment{Start: segment.Start, End: segment.End, Text: segment.Text})
	}
	return output, nil
}

// pieceCost assumes each request is billed in whole seconds, rounded up.
func pieceCost(piece audio.Piece, perMinute int64) int64 {
	return int64(math.Ceil(math.Ceil(piece.End-piece.Start) * float64(perMinute) / 60))
}

func report(pack, pin string, out io.Writer) error {
	m, err := benchmark.LoadManifest(filepath.Join(pack, "score.json"), pin, time.Now())
	if err != nil {
		return err
	}
	scored, err := benchmark.Run(m, benchmark.RunOptions{Split: "all", UnsealHeldOut: true})
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Words, names and timing are out of 100. Timing counts words placed within the manifest's tolerance.")
	for _, candidate := range m.Candidates {
		var seconds, audioHours float64
		sums, counts := map[string]float64{}, map[string]float64{}
		var cost int64
		completed, problems := 0, 0
		for _, run := range scored.Runs {
			if run.Candidate != candidate.ID {
				continue
			}
			if run.Score == nil || run.ElapsedSec == nil || run.CostMicro == nil {
				problems++
				fmt.Fprintf(out, "  %s %s repeat %d: %s\n", run.Candidate, run.Sample, run.Repeat, run.Status)
				continue
			}
			completed++
			// A category is absent when the reference has nothing to check it with.
			for category, score := range run.Score.Categories {
				sums[category] += score
				counts[category]++
			}
			seconds += *run.ElapsedSec
			audioHours += run.AudioHours
			cost += *run.CostMicro
			// Missing speech, invented speech, and wrong names or numbers that
			// the reference marks as critical.
			for _, problem := range append(run.Score.Disqualify, run.Score.Critical...) {
				problems++
				fmt.Fprintf(out, "  %s %s repeat %d: %s\n", run.Candidate, run.Sample, run.Repeat, problem)
			}
		}
		mean := func(category string) string {
			if counts[category] == 0 {
				return "unknown"
			}
			return fmt.Sprintf("%.1f", sums[category]/counts[category])
		}
		fmt.Fprintf(out, "%-15s %d completed, %d problems  words %s  names %s  timing %s  %.1fs and $%.4f per audio minute\n",
			candidate.ID, completed, problems, mean(benchmark.CatWords), mean(benchmark.CatEntities), mean(benchmark.CatTiming),
			seconds/math.Max(1e-9, audioHours*60), float64(cost)/1e6/math.Max(1e-9, audioHours*60))
	}
	return nil
}
