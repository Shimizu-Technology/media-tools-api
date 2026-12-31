// mtbench runs the offline transcription benchmark.
//
// It reads a reviewed, digest-pinned manifest and replays recorded fixture
// outputs. It never opens a network connection: this build contains no
// provider adapters, and live manifests are refused. See docs/BENCHMARK.md.
//
// Usage:
//
//	mtbench digest <file>
//	mtbench verify  --manifest <path> --pin <sha256>
//	mtbench run     --manifest <path> --pin <sha256> [--split dev|heldout|all] [--unseal-heldout] [--json <out>]
//	mtbench show    --manifest <path> --pin <sha256> --candidate <id> --sample <code> [--repeat N] [--unseal-heldout]
//	mtbench ledger status  --dir <path> --trial <id>
//	mtbench ledger recover --dir <path> --trial <id> --reason <text>
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, stderr io.Writer) (status int) {
	// A full disk or broken pipeline must not look like a successful export.
	stdout := bufio.NewWriter(out)
	defer func() {
		if err := stdout.Flush(); err != nil {
			status = 1
		}
	}()
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	var err error
	switch args[0] {
	case "digest":
		err = cmdDigest(args[1:], stdout)
	case "verify":
		err = cmdVerify(args[1:], stdout)
	case "run":
		err = cmdRun(args[1:], stdout)
	case "show":
		err = cmdShow(args[1:], stdout)
	case "ledger":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		err = cmdLedger(ctx, args[1:], stdout)
	case "text":
		err = cmdText(args[1:], stdout)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		usage(stderr)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "mtbench: refused: %v\n", err)
		if errors.Is(err, flag.ErrHelp) {
			return 2
		}
		return 1
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprint(w, `mtbench - offline transcription benchmark (no network, no provider calls)

  mtbench digest <file>
  mtbench verify  --manifest <path> --pin <sha256>
  mtbench run     --manifest <path> --pin <sha256> [--split dev|heldout|all] [--unseal-heldout] [--json <out>]
  mtbench show    --manifest <path> --pin <sha256> --candidate <id> --sample <code> [--repeat N] [--unseal-heldout]
  mtbench ledger status  --dir <path> --trial <id>
  mtbench ledger recover --dir <path> --trial <id> --reason <text>
  mtbench text verify|run|show --manifest <path> --pin <sha256> [...]
`)
}

type manifestFlags struct {
	path, pin string
	allowNet  bool
}

func (mf *manifestFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&mf.path, "manifest", "", "path to the reviewed manifest")
	fs.StringVar(&mf.pin, "pin", "", "reviewed SHA-256 of the manifest file")
	fs.BoolVar(&mf.allowNet, "allow-network", false, "request network access (refused: no live adapters in this build)")
}

func (mf *manifestFlags) load() (*benchmark.Manifest, error) {
	if mf.allowNet {
		return nil, fmt.Errorf("%w: this build has no live provider adapters", benchmark.ErrNetworkDisabled)
	}
	if mf.path == "" {
		return nil, fmt.Errorf("%w: --manifest is required", benchmark.ErrManifestInvalid)
	}
	m, err := benchmark.LoadManifest(mf.path, mf.pin, benchmark.SystemClock{}.Now())
	if err != nil {
		return nil, err
	}
	if m.Mode != benchmark.ModeOffline {
		return nil, fmt.Errorf("%w: live adapters are not part of this build", benchmark.ErrNetworkDisabled)
	}
	return m, nil
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func cmdDigest(args []string, out io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("digest takes exactly one file")
	}
	d, _, err := benchmark.DigestFile(args[0])
	if err != nil {
		return err
	}
	fmt.Fprintln(out, d)
	return nil
}

func cmdVerify(args []string, out io.Writer) error {
	fs := newFlags("verify")
	var mf manifestFlags
	mf.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := mf.load()
	if err != nil {
		return err
	}
	if _, err := m.VerifySamples(m.SampleCodes("all")); err != nil {
		return err
	}
	for i := range m.Samples {
		if _, err := benchmark.LoadReference(m, &m.Samples[i]); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "manifest ok: trial %s rev %d, %s evidence, %s mode, %d samples fingerprinted, %d candidates\n",
		m.TrialID, m.Revision, m.Evidence, m.Mode, len(m.Samples), len(m.Candidates))
	return nil
}

func cmdRun(args []string, out io.Writer) error {
	fs := newFlags("run")
	var mf manifestFlags
	mf.register(fs)
	split := fs.String("split", benchmark.SplitDev, "dev, heldout or all")
	unseal := fs.Bool("unseal-heldout", false, "allow scoring the sealed held-out split")
	jsonOut := fs.String("json", "", "write the full JSON report to this path (keep it private)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := mf.load()
	if err != nil {
		return err
	}
	rep, err := benchmark.Run(m, benchmark.RunOptions{Split: *split, UnsealHeldOut: *unseal})
	if err != nil {
		return err
	}
	if err := rep.WriteText(out); err != nil {
		return err
	}
	if *jsonOut != "" {
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		if err := writeReport(*jsonOut, append(b, '\n')); err != nil {
			return err
		}
		fmt.Fprintf(out, "\nreport written to %s\n", *jsonOut)
	}
	return nil
}

// Create the replacement privately before exposing any report bytes.
// Renaming in the same directory also keeps a previous report intact on failure.
func writeReport(path string, data []byte) (err error) {
	if info, statErr := os.Lstat(path); statErr == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("report target must be a regular file")
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".mtbench-*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(f.Name()))
		}
	}()
	_, writeErr := f.Write(data)
	if err = errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func cmdShow(args []string, out io.Writer) error {
	fs := newFlags("show")
	var mf manifestFlags
	mf.register(fs)
	cand := fs.String("candidate", "", "candidate id")
	sample := fs.String("sample", "", "sample code")
	repeat := fs.Int("repeat", 1, "repeat number")
	unseal := fs.Bool("unseal-heldout", false, "allow opening a held-out sample")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := mf.load()
	if err != nil {
		return err
	}
	ins, err := benchmark.Inspect(m, *cand, *sample, *repeat, *unseal)
	if err != nil {
		return err
	}
	if ins.Evidence == benchmark.EvidenceSynthetic {
		fmt.Fprintln(out, benchmark.SyntheticLabel)
	}
	review := "unchecked"
	if ins.ReferenceChecked {
		review = "checked"
	}
	fmt.Fprintf(out, "reference review: %s\n", review)
	r := ins.Run
	fmt.Fprintf(out, "candidate %s  sample %s  repeat %d  status %s  attempts %d\n", ins.Candidate, r.Sample, *repeat, r.Status, r.Attempts)
	fmt.Fprintf(out, "pinned model %s@%s  recorded model %s@%s\n", ins.PinnedModel, ins.PinnedVersion, orUnknown(r.ActualModel), orUnknown(r.ActualVersion))
	cost := "unknown"
	if r.CostMicro != nil {
		cost = fmt.Sprintf("$%.4f (all attempts)", float64(*r.CostMicro)/1e6)
	}
	elapsed := "unknown"
	if r.ElapsedSec != nil {
		elapsed = fmt.Sprintf("%.3fs", *r.ElapsedSec)
	}
	fmt.Fprintf(out, "elapsed %s  extra processing %.3fs  cost %s\n", elapsed, r.ExtraSec, cost)
	for _, f := range r.Failures {
		fmt.Fprintf(out, "failed attempt %d: %s\n", f.Attempt, f.Category)
	}
	for _, f := range r.Flags {
		fmt.Fprintf(out, "flag: %s\n", f)
	}
	for _, ex := range ins.Excerpts {
		fmt.Fprintf(out, "\n[%7.1f-%7.1f]", ex.Start, ex.End)
		switch {
		case ex.Inaudible:
			fmt.Fprintf(out, " inaudible span (%s), gap declared: %v\n", review, ex.GapDeclared)
			continue
		case ex.GapDeclared:
			fmt.Fprint(out, " (gap declared)")
		}
		fmt.Fprintf(out, "\n  reference : %s\n  hypothesis: %s\n", ex.Reference, orMissing(ex.Hypothesis))
	}
	if len(ins.Anchors) > 0 {
		fmt.Fprintln(out, "\nanchors:")
	}
	for _, a := range ins.Anchors {
		if !a.Found {
			fmt.Fprintf(out, "  %-14s ref %7.2fs  not found\n", a.Word, a.RefTime)
			continue
		}
		fmt.Fprintf(out, "  %-14s ref %7.2fs  hyp %7.2fs  delta %+.2fs\n", a.Word, a.RefTime, a.Estimated, a.Estimated-a.RefTime)
	}
	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return "UNRECORDED"
	}
	return s
}

func orMissing(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(nothing recognized)"
	}
	return s
}

func cmdLedger(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("ledger needs status or recover")
	}
	fs := newFlags("ledger")
	dir := fs.String("dir", "", "private ledger directory")
	trial := fs.String("trial", "", "trial id")
	reason := fs.String("reason", "", "why recovery is needed")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	l, err := benchmark.OpenLedger(*dir, *trial, benchmark.SystemClock{})
	if err != nil {
		return err
	}
	switch args[0] {
	case "status":
		s, err := l.Status(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "trial %s  records %d  manifest rev %d  frozen %v\n", s.Trial, s.Records, s.ManifestRev, s.Frozen)
		fmt.Fprintf(out, "cap %d  settled %d  pending %d  ambiguous/expired %d  committed %d  remaining %d (micro-USD)\n",
			s.CapMicro, s.SettledMicro, s.PendingMicro, s.AmbiguousMicro, s.CommittedMicro, s.RemainingMicro)
		for _, r := range s.Reservations {
			fmt.Fprintf(out, "  %s#%d  %s  reserved %d  actual %d\n", r.OpID, r.Attempt, r.State, r.ReservedMicro, r.ActualMicro)
		}
	case "recover":
		if strings.TrimSpace(*reason) == "" {
			return fmt.Errorf("--reason is required")
		}
		ok, err := l.Recover(ctx, *reason)
		if err != nil {
			return err
		}
		if ok {
			fmt.Fprintln(out, "truncated an incomplete final record and logged the recovery")
		} else {
			fmt.Fprintln(out, "no incomplete record found; nothing changed")
		}
	default:
		return fmt.Errorf("unknown ledger command %q", args[0])
	}
	return nil
}
