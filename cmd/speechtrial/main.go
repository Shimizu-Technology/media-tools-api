// speechtrial compares whisper-1 with gpt-transcribe on approved recordings,
// through the same code the server uses, inside a hard spending cap.
//
//	speechtrial plan   --pack <dir> --approval-ref <text> --cap-usd 2
//	speechtrial run    --pack <dir> --pin <sha256> --balance-usd 5 --allow-network
//	speechtrial report --pack <dir> --pin <sha256>
//
// plan sends nothing. It checks the recordings, writes trial.json and prints its
// pin, the minutes and the cost.
//
// run sends audio to OpenAI and costs money. It uses the key in
// OPENAI_TRIAL_API_KEY, or with --use-app-key the one in OPENAI_API_KEY. Step 1
// has one spending record, always in the same place. Running again, a new plan
// or another approval text never starts a new cap.
//
// report sends nothing. It scores the recorded answers, and fails unless every
// recording has a complete answer and a reference that a person checked, and the
// scorer finds no serious error in an answer of gpt-transcribe.
//
// This is step 1 only: the nine generated recordings, for at most $2 in total,
// over all plans. Real recordings need their own change to this code.
// Run it on macOS from the top of the repository, because plan and run generate
// the recordings again to check that the pack holds nothing else.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
)

const (
	trialKeyVariable = "OPENAI_TRIAL_API_KEY"
	appKeyVariable   = "OPENAI_API_KEY"
	planFile         = "trial.json"
	stepName         = "speech"
	pieceConcurrency = 3 // The worker's default for one recording.
	attempts         = 3 // The same number as the server.
	whisperChunk     = 60
	whisperWhole     = 90 // The worker sends anything shorter in one request.
	sampleRate       = 16000

	step1Name        = "speech-step1" // Names the spending record. Never change it.
	step1CapMicroUSD = 2_000_000
	generatorScript  = "tools/generate-speech156-fixtures.py"
)

// List prices in millionths of a dollar per minute, read on January 1, 2027.
// https://developers.openai.com/api/docs/pricing
// OpenAI's example answer for gpt-transcribe reports usage in tokens, but the
// only price it has is per minute. So token usage in an answer is normal, and we
// do not price it.
// https://developers.openai.com/api/reference/resources/audio/subresources/transcriptions/methods/create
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
	approval := flags.String("approval-ref", "", "where the owner approved this trial, kept as a note")
	capUSD := flags.Float64("cap-usd", 0, "hard cap for the whole trial")
	repeats := flags.Int("repeats", 3, "times each recording is sent to each model")
	pin := flags.String("pin", "", "the pin that plan printed")
	balance := flags.Float64("balance-usd", 0, "prepaid balance shown in the OpenAI dashboard")
	network := flags.Bool("allow-network", false, "really send audio and spend money")
	appKey := flags.Bool("use-app-key", false, "use the key in "+appKeyVariable+" instead of a separate one")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	switch args[0] {
	case "plan":
		return plan(ctx, *pack, *approval, *capUSD, *repeats, out)
	case "run":
		return run(ctx, *pack, *pin, *appKey, micro(*balance), *network, out)
	case "report":
		err := report(ctx, *pack, *pin, out)
		if err != nil {
			fmt.Fprintln(out, "NOT A PASS")
		}
		return err
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func micro(usd float64) int64 { return int64(math.Round(usd * 1e6)) }

func chooseKey(useAppKey bool) (string, error) {
	trial, app := os.Getenv(trialKeyVariable), os.Getenv(appKeyVariable)
	switch {
	case useAppKey && app == "":
		return "", fmt.Errorf("%s is empty", appKeyVariable)
	case useAppKey:
		return app, nil
	case trial == "" || trial == app:
		return "", fmt.Errorf("%s must hold a key made for this trial, not the app's key. To use the app's key anyway, add --use-app-key", trialKeyVariable)
	}
	return trial, nil
}

func plan(ctx context.Context, pack, approval string, capUSD float64, repeats int, out io.Writer) error {
	if strings.TrimSpace(approval) == "" {
		return errors.New("--approval-ref must say where the owner approved this trial")
	}
	raw, err := os.ReadFile(filepath.Join(pack, "manifest.json"))
	if err != nil {
		return err
	}
	var m benchmark.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	now := time.Now().UTC()
	// The text is only a note. If it named the spending record, a typing error
	// would start a second cap. The time makes each plan newer than the last one.
	m.TrialID, m.ApprovalRef, m.ApprovalNote = step1Name, step1Name, strings.TrimSpace(approval)
	m.Revision = int(now.Unix())
	m.Evidence, m.Mode, m.ExpiresAt = benchmark.EvidenceLive, benchmark.ModeLive, now.Add(7*24*time.Hour).Truncate(time.Second)
	m.Repeats, m.MaxAttempts = repeats, attempts
	m.Budget = benchmark.Budget{CapMicroUSD: micro(capUSD), Currency: "USD", LeaseSeconds: 600}

	m.Candidates = nil
	var ids []string
	zero := int64(0)
	for _, model := range []string{"whisper-1", audio.GPTTranscribe} {
		price := prices[model]
		ids = append(ids, model)
		m.Candidates = append(m.Candidates, benchmark.Candidate{
			ID: model, Kind: "speech", Adapter: "openai", Provider: "openai", Model: model, Version: model,
			Preprocess: "64k mono 16 kHz mp3", Outputs: "recorded/" + model,
			Capabilities: benchmark.Capabilities{Timestamps: true},
			Steps: []benchmark.Step{{Name: stepName, Host: "api.openai.com", Pricing: benchmark.Pricing{
				PerAudioMinuteMicroUSD: &price, PerRequestMicroUSD: &zero, PerMBEgressMicroUSD: &zero, PerMBStorageMicroUSD: &zero,
			}}},
		})
	}
	m.Dir = pack
	seconds, unchecked := 0.0, 0
	for i := range m.Samples {
		sample := &m.Samples[i]
		sample.Destinations = ids
		seconds += sample.DurationSec
		digest, size, err := benchmark.DigestFile(m.Resolve(sample.Path))
		if err != nil {
			return err
		}
		// An approval is for the recording the manifest names, not for another
		// file that has taken its place.
		if sample.SHA256 != "" && sample.SHA256 != digest {
			return fmt.Errorf("recording %s is not the file in manifest.json: its SHA-256 differs", sample.Code)
		}
		sample.SHA256, sample.SizeBytes = digest, size
		// A reviewer may have corrected the reference, so that is pinned now.
		if sample.ReferenceSHA256, _, err = benchmark.DigestFile(m.Resolve(sample.Reference)); err != nil {
			return err
		}
		reference, err := benchmark.LoadReference(&m, sample)
		if err != nil {
			return err
		}
		if !reference.Checked {
			unchecked++
		}
		if err := tryPrepare(ctx, &m, sample); err != nil {
			return err
		}
	}
	if err := m.Validate(now); err != nil {
		return err
	}
	if err := checkStep1(ctx, &m); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(pack, planFile), encoded, 0o600); err != nil {
		return err
	}
	minutes, cost := seconds/60*float64(repeats), 0.0
	for _, model := range ids {
		cost += minutes * float64(prices[model]) / 1e6
	}
	fmt.Fprintf(out, "pin %s\n%d recordings, %.1f minutes to each model over %d repeats, about $%.2f in total, cap $%.2f\n",
		benchmark.DigestBytes(encoded), len(m.Samples), minutes, repeats, cost, capUSD)
	fmt.Fprintln(out, "The cap covers everything sent for step 1, also by earlier plans.")
	if unchecked > 0 {
		fmt.Fprintf(out, "%d references are not checked by a person, so the report cannot pass. Check them, then plan again.\n", unchecked)
	}
	return nil
}

// generatePack writes the nine recordings of step 1. Tests replace it.
var generatePack = func(ctx context.Context, dir string) error {
	if message, err := exec.CommandContext(ctx, "python3", "-B", generatorScript, "--out", dir).CombinedOutput(); err != nil {
		return fmt.Errorf("generate the recordings again, from the top of the repository on macOS: %w (%s)", err, bytes.TrimSpace(message))
	}
	return nil
}

// checkStep1 refuses everything that step 1 was not approved for. What a pack
// says about itself proves nothing, so the recordings are generated again from
// the texts in this repository. The same Mac makes identical files every time.
func checkStep1(ctx context.Context, m *benchmark.Manifest) error {
	if m.Budget.CapMicroUSD > step1CapMicroUSD {
		return fmt.Errorf("step 1 is approved for at most $%.2f", step1CapMicroUSD/1e6)
	}
	parent, err := os.MkdirTemp("", "speechtrial-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(parent)
	dir := filepath.Join(parent, "pack")
	if err := generatePack(ctx, dir); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	var generated benchmark.Manifest
	if err := json.Unmarshal(raw, &generated); err != nil {
		return err
	}
	generated.Dir = dir
	if len(m.Samples) != len(generated.Samples) {
		return fmt.Errorf("step 1 allows only the %d generated recordings, and this pack has %d", len(generated.Samples), len(m.Samples))
	}
	for i := range generated.Samples {
		want := &generated.Samples[i]
		got, ok := m.Sample(want.Code)
		if !ok || got.SHA256 != want.SHA256 {
			return fmt.Errorf("step 1 allows only the generated recordings, and %s is not the one this repository generates on this Mac", want.Code)
		}
		wantReference, err := benchmark.LoadReference(&generated, want)
		if err != nil {
			return err
		}
		gotReference, err := benchmark.LoadReference(m, got)
		if err != nil {
			return err
		}
		if spoken(wantReference) != spoken(gotReference) {
			return fmt.Errorf("the reference for %s does not have the generated text, names and numbers. A reviewer may correct only its times", want.Code)
		}
	}
	return nil
}

// spoken is what a reference says apart from its times.
func spoken(reference benchmark.Reference) string {
	var text strings.Builder
	for _, excerpt := range reference.Excerpts {
		fmt.Fprintf(&text, "%q %q %t\n", excerpt.Speaker, excerpt.Text, excerpt.Inaudible)
	}
	fmt.Fprintf(&text, "%+v %q", reference.Entities, reference.FigureAliases)
	return text.String()
}

// homeDir asks the system's user list. $HOME and the like could be changed, and
// that would start a second cap.
var homeDir = func() (string, error) {
	current, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return "", err
	}
	return current.HomeDir, nil
}

// openLedger finds the spending record. Its name is fixed, so all plans share one
// cap, whatever a plan says about itself.
func openLedger() (*benchmark.Ledger, error) {
	home, err := homeDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, ".media-tools-speech-trial")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return benchmark.OpenLedger(dir, step1Name, benchmark.SystemClock{})
}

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

// receipt ties a recorded answer to the plan and the recording it came from.
type receipt struct {
	Plan         string `json:"plan"`
	SampleSHA256 string `json:"sample_sha256"`
	AnswerSHA256 string `json:"answer_sha256"`
	AppKey       bool   `json:"app_key"`
}

func answerPath(m *benchmark.Manifest, candidate *benchmark.Candidate, sample *benchmark.Sample, repeat int, suffix string) string {
	return m.Resolve(filepath.Join(candidate.Outputs, sample.Code, fmt.Sprintf("r%d%s.json", repeat, suffix)))
}

// finished returns the receipt of a completed answer for exactly this plan and
// recording, or nil.
func finished(m *benchmark.Manifest, candidate *benchmark.Candidate, sample *benchmark.Sample, repeat int) *receipt {
	rawAnswer, answerErr := os.ReadFile(answerPath(m, candidate, sample, repeat, "-a1"))
	rawReceipt, receiptErr := os.ReadFile(answerPath(m, candidate, sample, repeat, "-receipt"))
	var answer benchmark.AttemptOutput
	var r receipt
	if answerErr != nil || receiptErr != nil || json.Unmarshal(rawAnswer, &answer) != nil || json.Unmarshal(rawReceipt, &r) != nil ||
		answer.Status != benchmark.AttemptCompleted || r.Plan != m.Digest || r.SampleSHA256 != sample.SHA256 ||
		r.AnswerSHA256 != benchmark.DigestBytes(rawAnswer) {
		return nil
	}
	return &r
}

func writeJSON(path string, value any) (digest string, err error) {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	return benchmark.DigestBytes(encoded), os.WriteFile(path, encoded, 0o600)
}

func run(ctx context.Context, pack, pin string, useAppKey bool, balance int64, network bool, out io.Writer) error {
	key, err := chooseKey(useAppKey)
	if err != nil {
		return err
	}
	clock := benchmark.SystemClock{}
	m, err := benchmark.LoadManifest(filepath.Join(pack, planFile), pin, clock.Now())
	if err != nil {
		return err
	}
	if err := checkStep1(ctx, m); err != nil {
		return err
	}
	codes := m.SampleCodes("all")
	verified, err := m.VerifySamples(codes)
	if err != nil {
		return err
	}
	ledger, err := openLedger()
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
	http.DefaultTransport = &benchmark.GuardedTransport{Base: noRedirects{original}, Clock: clock}
	defer func() { http.DefaultTransport = original }()
	// Go's HTTP code can log raw bytes that a server sent at the wrong moment.
	logs := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(logs)

	for repeat := 1; repeat <= m.Repeats; repeat++ {
		for _, code := range codes {
			for i := range m.Candidates {
				candidate := &m.Candidates[i]
				sample, _ := m.Sample(code)
				if finished(m, candidate, sample, repeat) != nil {
					continue
				}
				answer, err := transcribe(ctx, gate, candidate, sample, repeat, key)
				if err != nil {
					// Stop, so that a wrong key or an empty balance does not use
					// up the cap. Running again sends this recording again.
					return fmt.Errorf("%s, recording %s, repeat %d: %w", candidate.ID, code, repeat, err)
				}
				digest, err := writeJSON(answerPath(m, candidate, sample, repeat, "-a1"), answer)
				if err != nil {
					return err
				}
				if _, err := writeJSON(answerPath(m, candidate, sample, repeat, "-receipt"), receipt{
					Plan: m.Digest, SampleSHA256: sample.SHA256, AnswerSHA256: digest, AppKey: useAppKey,
				}); err != nil {
					return err
				}
				fmt.Fprintf(out, "%-15s %-8s repeat %d  %.1fs\n", candidate.ID, code, repeat, float64(*answer.ElapsedMs)/1000)
			}
		}
	}
	status, err := ledger.Status(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "spent about $%.4f of $%.2f at list prices\n", float64(status.CommittedMicro)/1e6, float64(status.CapMicro)/1e6)
	return nil
}

// tryPrepare finds a bad recording while planning, before anything is paid for.
func tryPrepare(ctx context.Context, m *benchmark.Manifest, sample *benchmark.Sample) error {
	dir, err := os.MkdirTemp("", "speechtrial-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	_, err = prepare(ctx, m, sample, dir)
	return err
}

// prepare makes the same MP3 as transcodeForWhisper in the worker. It works on a
// private copy whose content matches the plan, so the file cannot change between
// the check and the use.
func prepare(ctx context.Context, m *benchmark.Manifest, sample *benchmark.Sample, dir string) (string, error) {
	source, err := os.OpenInRoot(m.Dir, sample.Path)
	if err != nil {
		return "", err
	}
	defer source.Close()
	copied := filepath.Join(dir, "source")
	target, err := os.OpenFile(copied, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(target, hash), source)
	if err := errors.Join(copyErr, target.Close()); err != nil {
		return "", err
	}
	if hex.EncodeToString(hash.Sum(nil)) != sample.SHA256 {
		return "", fmt.Errorf("recording %s is not the file in the plan: its SHA-256 differs", sample.Code)
	}

	// Playlists and similar formats can make ffmpeg open other files. Only plain
	// audio containers are allowed, and only from disk.
	prepared := filepath.Join(dir, "recording.mp3")
	if message, err := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error",
		"-protocol_whitelist", "file", "-format_whitelist", "wav,mp3,mov,aac,flac,ogg,matroska", "-i", "file:"+copied,
		"-map", "0:a:0", "-ac", "1", "-ar", fmt.Sprint(sampleRate), "-c:a", "libmp3lame", "-b:a", "64k", prepared).CombinedOutput(); err != nil {
		return "", fmt.Errorf("recording %s is not a plain audio file that ffmpeg can read: %w (%s)", sample.Code, err, bytes.TrimSpace(message))
	}
	data, err := os.ReadFile(prepared)
	if err != nil {
		return "", err
	}
	seconds, err := measure(ctx, data)
	if err != nil {
		return "", err
	}
	if math.Abs(seconds-sample.DurationSec) > 1 {
		return "", fmt.Errorf("recording %s lasts %.1f seconds, but the manifest says %.1f", sample.Code, seconds, sample.DurationSec)
	}
	return prepared, nil
}

// measure decodes audio and counts its samples. A header can be wrong.
func measure(ctx context.Context, data []byte) (float64, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", "pipe:0", "-ac", "1", "-ar", fmt.Sprint(sampleRate), "-f", "s16le", "pipe:1")
	cmd.Stdin = bytes.NewReader(data)
	var decoded counter
	cmd.Stdout = &decoded
	if err := cmd.Run(); err != nil || decoded == 0 {
		return 0, fmt.Errorf("measure the audio: %d bytes decoded, %v", decoded, err)
	}
	return float64(decoded) / (2 * sampleRate), nil
}

type counter int64

func (c *counter) Write(p []byte) (int, error) {
	*c += counter(len(p))
	return len(p), nil
}

// upload is exactly what one request sends.
type upload struct {
	audio.Piece
	data    []byte
	seconds float64
}

// whisperChunks cuts like splitAudioForWhisper in the worker.
func whisperChunks(ctx context.Context, prepared string, seconds float64) ([]audio.Piece, error) {
	if seconds < whisperWhole {
		return []audio.Piece{{Path: prepared, End: seconds}}, nil
	}
	pattern := strings.TrimSuffix(prepared, ".mp3") + ".part-%04d.mp3"
	if message, err := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-i", prepared, "-map", "0:a:0", "-c", "copy",
		"-f", "segment", "-segment_format", "mp3", "-segment_time", fmt.Sprint(whisperChunk), "-reset_timestamps", "1", pattern).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("cut the recording: %w (%s)", err, message)
	}
	var chunks []audio.Piece
	for start := 0.0; start < seconds; start += whisperChunk {
		chunks = append(chunks, audio.Piece{Path: fmt.Sprintf(pattern, len(chunks)), Start: start, End: min(start+whisperChunk, seconds)})
	}
	return chunks, nil
}

func transcribe(ctx context.Context, gate *benchmark.Gate, candidate *benchmark.Candidate, sample *benchmark.Sample, repeat int, key string) (*benchmark.AttemptOutput, error) {
	dir, err := os.MkdirTemp("", "speechtrial-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	started := time.Now()
	prepared, err := prepare(ctx, gate.Manifest, sample, dir)
	if err != nil {
		return nil, err
	}
	transcriber := audio.NewTranscriberWithOptions(key, audio.TranscriberOptions{Model: candidate.Model})
	var pieces []audio.Piece
	if transcriber.TimesByPiece() {
		pieces, err = audio.SplitAtPauses(ctx, prepared)
	} else {
		pieces, err = whisperChunks(ctx, prepared, sample.DurationSec)
	}
	if err != nil {
		return nil, err
	}
	// The server does not measure its requests, so this time does not count.
	measuring := time.Now()
	price := *candidate.Steps[0].Pricing.PerAudioMinuteMicroUSD
	var cost atomic.Int64
	uploads := map[string]upload{}
	cutter, err := audio.NewCutter(ctx, pieces)
	if err != nil {
		return nil, err
	}
	defer cutter.Close()
	load := func(ctx context.Context, piece audio.Piece) (u upload, err error) {
		u.Piece = piece
		if u.data, err = os.ReadFile(piece.Path); err != nil {
			return u, err
		}
		u.seconds, err = measure(ctx, u.data)
		cost.Add(requestCost(u.seconds, price))
		return u, err
	}
	for _, piece := range pieces {
		if err := cutter.Cut(piece); err != nil {
			return nil, err
		}
		if uploads[piece.Path], err = load(ctx, piece); err != nil {
			return nil, err
		}
	}
	started = started.Add(time.Since(measuring))

	// A recording that is sent again needs request names of its own. The
	// spending record has grown since the last time, so its length is unique.
	// The counter tells its requests apart.
	status, err := gate.Ledger.Status(ctx)
	if err != nil {
		return nil, err
	}
	var asked atomic.Int64
	result, gaps, err := audio.TranscribePieces(ctx, pieces, pieceConcurrency, func(ctx context.Context, piece audio.Piece) (*audio.TranscriptionResult, error) {
		u, ok := uploads[piece.Path]
		if !ok { // The wider request about a blank piece.
			var err error
			if u, err = load(ctx, piece); err != nil {
				return nil, err
			}
		}
		return send(ctx, gate, transcriber, u, price, benchmark.DispatchRequest{
			Candidate: candidate.ID, Step: stepName, Sample: sample.Code,
			OpID: fmt.Sprintf("%s.%s.r%d.n%d.%d", candidate.ID, sample.Code, repeat, status.Records, asked.Add(1)),
		})
	})
	if err != nil {
		return nil, err
	}
	elapsed, total := time.Since(started).Milliseconds(), cost.Load()
	output := &benchmark.AttemptOutput{
		Status: benchmark.AttemptCompleted, ElapsedMs: &elapsed, CostMicroUSD: &total,
		ActualModel: result.Model, ActualVersion: result.Model, // Blank if the answers do not say.
	}
	for _, segment := range result.Segments {
		output.Segments = append(output.Segments, benchmark.Segment{Start: segment.Start, End: segment.End, Text: segment.Text})
	}
	for _, gap := range gaps {
		output.Gaps = append(output.Gaps, benchmark.Span{Start: gap.Start, End: gap.End, Reason: gap.Reason})
	}
	return output, nil
}

// send reserves, sends and settles one upload.
func send(ctx context.Context, gate *benchmark.Gate, transcriber *audio.Transcriber, u upload, price int64, request benchmark.DispatchRequest) (*audio.TranscriptionResult, error) {
	request.DurationSec, request.SizeBytes = u.seconds, int64(len(u.data))
	for request.Attempt = 1; ; request.Attempt++ {
		var result *audio.TranscriptionResult
		_, err := gate.Execute(ctx, request, func(ctx context.Context) (benchmark.Outcome, error) {
			var err error
			result, err = transcriber.Transcribe(ctx, bytes.NewReader(u.data), "audio"+filepath.Ext(u.Path))
			if err == nil && result.Model != "" && result.Model != request.Candidate {
				err = audio.ErrOtherModel // The server refuses this only for gpt-transcribe.
			}
			// An error answer is counted as if it was billed. With no answer at
			// all, or one from a model with an unknown price, the gate keeps the
			// full reservation and allows no retry.
			var answered *audio.WhisperAPIError
			return benchmark.Outcome{ActualMicro: requestCost(u.seconds, price), CostKnown: err == nil || errors.As(err, &answered)}, hideAnswer(err)
		})
		var refused *audio.WhisperAPIError
		if !errors.As(err, &refused) {
			return result, err
		}
		if request.Attempt == attempts || refused.OutOfCredits() || refused.StatusCode != http.StatusTooManyRequests && refused.StatusCode < 500 {
			return nil, err
		}
		select {
		case <-time.After(max(refused.RetryAfter, time.Duration(request.Attempt)*time.Second)):
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

// noRedirects refuses redirects before Go follows them or repeats their address.
type noRedirects struct{ base http.RoundTripper }

var errRedirect = errors.New("OpenAI answered with a redirect, and redirects are refused")

func (t noRedirects) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(r)
	if err == nil && response.StatusCode >= 300 && response.StatusCode < 400 {
		response.Body.Close()
		return nil, errRedirect
	}
	return response, err
}

// hiddenError prints our own words. The cause stays available to the code.
type hiddenError struct {
	text  string
	cause error
}

func (e hiddenError) Error() string { return e.text }
func (e hiddenError) Unwrap() error { return e.cause }

// knownNames are the error names we print. Any other name could be anything.
var knownNames = []string{
	"invalid_request_error", "authentication_error", "permission_error", "rate_limit_error", "server_error", "tokens", "requests",
	"invalid_api_key", "insufficient_quota", "rate_limit_exceeded", "model_not_found", "credit_balance_exhausted",
	"api_key_spend_limit_exceeded", "project_spend_limit_exceeded",
}

// hideAnswer replaces every error that could repeat what the provider sent.
func hideAnswer(err error) error {
	var refused *audio.WhisperAPIError
	switch {
	case err == nil, errors.Is(err, benchmark.ErrNotSent), modelpolicy.Refused(err):
		return err // Nothing was sent, so there is nothing to repeat.
	case errors.Is(err, audio.ErrOtherModel):
		return audio.ErrOtherModel // Our own words, without the name.
	case errors.As(err, &refused):
		kind, code := refused.TypeAndCode()
		for _, name := range []*string{&kind, &code} {
			if !slices.Contains(knownNames, *name) {
				*name = "unknown"
			}
		}
		return hiddenError{fmt.Sprintf("OpenAI answered with status %d, code %s, type %s", refused.StatusCode, code, kind), err}
	case errors.Is(err, errRedirect):
		return hiddenError{errRedirect.Error(), err}
	case errors.Is(err, context.Canceled):
		return hiddenError{"stopped", err}
	}
	return hiddenError{"no usable answer came from OpenAI: the connection failed, it took too long, or the answer was not readable", err}
}

// requestCost assumes each request is billed in whole seconds, rounded up.
func requestCost(seconds float64, perMinute int64) int64 {
	return int64(math.Ceil(math.Ceil(seconds) * float64(perMinute) / 60))
}

func report(ctx context.Context, pack, pin string, out io.Writer) error {
	m, err := benchmark.LoadManifest(filepath.Join(pack, planFile), pin, time.Now())
	if err != nil {
		return fmt.Errorf("the plan does not match: %w", err)
	}
	ledger, err := openLedger()
	if err != nil {
		return err
	}
	status, err := ledger.Status(ctx)
	if err != nil {
		return fmt.Errorf("this computer has no spending record for this plan: %w", err)
	}

	var missing []string
	appKey := false
	for i := range m.Candidates {
		for _, code := range m.SampleCodes("all") {
			sample, _ := m.Sample(code)
			for repeat := 1; repeat <= m.Repeats; repeat++ {
				if r := finished(m, &m.Candidates[i], sample, repeat); r == nil {
					missing = append(missing, fmt.Sprintf("%s %s repeat %d has no completed answer for this plan", m.Candidates[i].ID, code, repeat))
				} else {
					appKey = appKey || r.AppKey
				}
			}
			// Both models share the references, so look at each one once.
			if i > 0 {
				continue
			}
			if reference, err := benchmark.LoadReference(m, sample); err != nil {
				return err
			} else if !reference.Checked {
				missing = append(missing, fmt.Sprintf("the reference for %s was not checked by a person", code))
			}
		}
	}

	// The scorer only accepts offline manifests. This copy of the plan replays
	// the recorded answers and cannot open a connection.
	m.Mode = benchmark.ModeOffline
	for i := range m.Candidates {
		m.Candidates[i].Adapter = benchmark.AdapterFixture
	}
	scored, err := benchmark.Run(m, benchmark.RunOptions{Split: "all", UnsealHeldOut: true})
	if err != nil {
		return err
	}
	unnamed := false
	fmt.Fprintln(out, "Words, names and timing are out of 100. Timing counts words placed within the manifest's tolerance.")
	for _, candidate := range m.Candidates {
		var seconds, audioHours float64
		sums, counts := map[string]float64{}, map[string]float64{}
		var cost int64
		completed, problems := 0, 0
		for _, run := range scored.Runs {
			sample, _ := m.Sample(run.Sample)
			if run.Candidate != candidate.ID || finished(m, &candidate, sample, run.Repeat) == nil {
				continue // Listed as missing already.
			}
			if run.Score == nil || run.ElapsedSec == nil || run.CostMicro == nil {
				missing = append(missing, fmt.Sprintf("%s %s repeat %d could not be scored", run.Candidate, run.Sample, run.Repeat))
				continue
			}
			completed++
			unnamed = unnamed || run.ActualModel == ""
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
		// whisper-1 is the baseline, so its problems are only printed.
		if problems > 0 && candidate.Model == audio.GPTTranscribe {
			missing = append(missing, fmt.Sprintf("%s has %d problems, listed above", candidate.ID, problems))
		}
		if completed == 0 {
			missing = append(missing, candidate.ID+" has no scored results")
		}
		mean := func(category string) string {
			if counts[category] == 0 {
				return "unknown"
			}
			return fmt.Sprintf("%.1f", sums[category]/counts[category])
		}
		minutes := math.Max(1e-9, audioHours*60)
		fmt.Fprintf(out, "%-15s %d completed, %d problems  words %s  names %s  timing %s  %.1fs and $%.4f per audio minute\n",
			candidate.ID, completed, problems, mean(benchmark.CatWords), mean(benchmark.CatEntities), mean(benchmark.CatTiming),
			seconds/minutes, float64(cost)/1e6/minutes)

		charged := int64(0)
		for _, reservation := range status.Reservations {
			if reservation.ManifestRev == m.Revision && strings.HasPrefix(reservation.OpID, candidate.ID+".") {
				if reservation.State == benchmark.StateSettled {
					charged += reservation.ActualMicro
				} else {
					charged += reservation.ReservedMicro
				}
			}
		}
		fmt.Fprintf(out, "%-15s $%.4f charged to the cap, of which $%.4f for retries and for answers that were not kept\n",
			"", float64(charged)/1e6, float64(charged-cost)/1e6)
	}
	fmt.Fprintf(out, "Total for step 1, over all plans: $%.4f of $%.2f at list prices.\n", float64(status.CommittedMicro)/1e6, float64(status.CapMicro)/1e6)
	if appKey {
		fmt.Fprintln(out, "This trial used the app's own key. The total in the OpenAI dashboard also includes the app's other usage, so it cannot confirm this cost.")
	} else {
		fmt.Fprintln(out, "Compare this with the usage of the trial key in the OpenAI dashboard.")
	}
	if unnamed {
		fmt.Fprintln(out, "OpenAI's answers do not name the model, so this shows which model we asked for, not proof of which one ran. That alone is not a failure.")
	}
	if len(missing) > 0 {
		return errors.New(strings.Join(missing, "\n  "))
	}
	fmt.Fprintln(out, "The trial is complete. Compare the numbers and problems above with the pass marks.")
	return nil
}
