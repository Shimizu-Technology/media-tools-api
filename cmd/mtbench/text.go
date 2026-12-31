package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark/textbench"
)

func cmdText(args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("text needs verify, run, or show")
	}
	switch args[0] {
	case "verify":
		return cmdTextVerify(args[1:], out)
	case "run":
		return cmdTextRun(args[1:], out)
	case "show":
		return cmdTextShow(args[1:], out)
	default:
		return fmt.Errorf("unknown text command %q (expected verify, run, or show)", args[0])
	}
}

type textManifestFlags struct {
	path, pin string
	allowNet  bool
}

func (mf *textManifestFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&mf.path, "manifest", "", "path to the reviewed text benchmark manifest")
	fs.StringVar(&mf.pin, "pin", "", "reviewed SHA-256 of the text benchmark manifest")
	fs.BoolVar(&mf.allowNet, "allow-network", false, "request network access (refused: no live text adapters in this build)")
}

func (mf *textManifestFlags) load() (*textbench.Manifest, error) {
	if mf.allowNet {
		return nil, fmt.Errorf("%w: this build has no live text adapters", textbench.ErrNetworkDisabled)
	}
	if mf.path == "" {
		return nil, fmt.Errorf("%w: --manifest is required", textbench.ErrManifestInvalid)
	}
	m, err := textbench.LoadManifest(mf.path, mf.pin, textbench.SystemClock{}.Now())
	if err != nil {
		return nil, err
	}
	if m.Mode != textbench.ModeOffline {
		return nil, fmt.Errorf("%w: live text adapters are not part of this build", textbench.ErrNetworkDisabled)
	}
	return m, nil
}

func cmdTextVerify(args []string, out io.Writer) error {
	fs := newFlags("text verify")
	var mf textManifestFlags
	mf.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := mf.load()
	if err != nil {
		return err
	}
	if err := m.VerifyCases(m.CaseCodes("all")); err != nil {
		return err
	}
	fmt.Fprintf(out, "text manifest ok: trial %s rev %d, %s evidence, %s mode, %d cases fingerprinted, %d candidates\n",
		m.TrialID, m.Revision, m.Evidence, m.Mode, len(m.Cases), len(m.Candidates))
	return nil
}

func cmdTextRun(args []string, out io.Writer) error {
	fs := newFlags("text run")
	var mf textManifestFlags
	mf.register(fs)
	split := fs.String("split", textbench.SplitDev, "dev, heldout, or all")
	unseal := fs.Bool("unseal-heldout", false, "allow scoring the sealed held-out split")
	jsonOut := fs.String("json", "", "write the full JSON report to this private path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := mf.load()
	if err != nil {
		return err
	}
	rep, err := textbench.Run(m, textbench.RunOptions{Split: *split, UnsealHeldOut: *unseal})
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

func cmdTextShow(args []string, out io.Writer) error {
	fs := newFlags("text show")
	var mf textManifestFlags
	mf.register(fs)
	cand := fs.String("candidate", "", "candidate id")
	caseCode := fs.String("case", "", "case code")
	repeat := fs.Int("repeat", 1, "repeat number")
	unseal := fs.Bool("unseal-heldout", false, "allow opening a held-out case")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := mf.load()
	if err != nil {
		return err
	}
	ins, err := textbench.Inspect(m, *cand, *caseCode, *repeat, *unseal)
	if err != nil {
		return err
	}
	if ins.Evidence == textbench.EvidenceSynthetic {
		fmt.Fprintln(out, textbench.SyntheticLabel)
	}
	fmt.Fprintf(out, "note: %s\n", textbench.ScreeningDisclaimer)
	r := ins.Run
	retOK, retReasons := ins.Retention.Passed(ins.Route, ins.Provider)
	fmt.Fprintf(out, "candidate %s [%s/%s]  case %s (%s, %s)  repeat %d  status %s  attempts %d\n",
		ins.Candidate, ins.Role, ins.Route, r.CaseCode, ins.Case.Task, ins.Case.Split, *repeat, r.Status, r.Attempts)
	fmt.Fprintf(out, "pinned model %s@%s  recorded model %s@%s  retention_passed=%v\n",
		ins.PinnedModel, ins.PinnedVersion, orUnknown(r.ActualModel), orUnknown(r.ActualVersion), retOK)
	for _, reason := range retReasons {
		fmt.Fprintf(out, "retention issue: %s\n", reason)
	}
	cost := "unknown"
	if r.CostMicro != nil {
		cost = fmt.Sprintf("$%.7f (all attempts)", float64(*r.CostMicro)/1e6)
	} else if r.CostLowerBound != nil {
		cost = fmt.Sprintf("unknown (at least $%.7f)", float64(*r.CostLowerBound)/1e6)
	}
	lat := "unknown"
	if r.ElapsedMs != nil {
		lat = fmt.Sprintf("%.0fms", *r.ElapsedMs)
	}
	fmt.Fprintf(out, "latency %s  extra %s  cost %s\n", lat, textbench.FormatExtra(r.ExtraMs, r.ExtraLowerBound), cost)
	for _, f := range r.Failures {
		fmt.Fprintf(out, "failed attempt %d: %s\n", f.Attempt, f.Category)
	}
	for _, f := range r.Flags {
		fmt.Fprintf(out, "flag: %s\n", f)
	}

	fmt.Fprintf(out, "\nprompt: %s\n", ins.Source.Prompt)
	fmt.Fprintf(out, "rubric: %s (expect_abstention=%v)\n", ins.Reference.RubricNotes, ins.Reference.ExpectAbstention)
	fmt.Fprintln(out, "\nsupplied evidence:")
	for _, it := range ins.Source.Items {
		fmt.Fprintf(out, "  item %s (%s)\n", it.ItemID, it.Title)
		for _, seg := range it.Segments {
			fmt.Fprintf(out, "    [%s %.1fs-%.1fs %s] %s\n", seg.ID, float64(seg.StartMS)/1000, float64(seg.EndMS)/1000, seg.Speaker, seg.Text)
		}
	}
	for _, g := range ins.Source.Gaps {
		fmt.Fprintf(out, "  gap [%s %.1fs-%.1fs]: %s\n", g.ItemID, float64(g.StartMS)/1000, float64(g.EndMS)/1000, g.Reason)
	}

	if ins.Payload != nil {
		p := ins.Payload
		fmt.Fprintln(out, "\ncandidate output:")
		if p.Abstained {
			fmt.Fprintf(out, "  ABSTAINED: %s\n", p.AbstentionReason)
		} else if p.AbstentionReason != "" {
			fmt.Fprintf(out, "  unexpected abstention reason: %s\n", p.AbstentionReason)
		}
		if p.FormattedTranscript != "" {
			fmt.Fprintf(out, "  formatted transcript: %s\n", p.FormattedTranscript)
		}
		if p.Title != "" {
			fmt.Fprintf(out, "  title: %s\n", p.Title)
		}
		writeClaim := func(label string, cl textbench.CitedClaim) {
			fmt.Fprintf(out, "  %s: %s  [citations: %s]\n", label, cl.Text, strings.Join(cl.Citations, ", "))
			for _, id := range cl.Citations {
				if seg, ok := ins.ResolvedCites[id]; ok {
					fmt.Fprintf(out, "    -> %s (%.1fs-%.1fs): %s\n", id, float64(seg.StartMS)/1000, float64(seg.EndMS)/1000, seg.Text)
				} else {
					fmt.Fprintf(out, "    -> %s: INVALID CITATION ID\n", id)
				}
			}
		}
		if p.Summary != nil {
			writeClaim("summary", *p.Summary)
		}
		for _, cl := range p.KeyPoints {
			writeClaim("key_point", cl)
		}
		for _, cl := range p.Decisions {
			writeClaim("decision", cl)
		}
		for _, cl := range p.ActionItems {
			writeClaim("action_item", cl)
		}
		if p.Answer != nil {
			writeClaim("answer", *p.Answer)
		}
		if r.Score != nil && r.Score.WordsUnchangedOK != nil {
			fmt.Fprintf(out, "  words_unchanged_ok: %v\n", *r.Score.WordsUnchangedOK)
		}
	}

	if r.Score != nil {
		fmt.Fprintf(out, "\nautomated screening: citations=%.1f facts=%.1f (%d/%d) abstention=%.1f\n",
			r.Score.Categories[textbench.CatCitations], r.Score.Categories[textbench.CatFacts],
			r.Score.MatchedFacts, r.Score.TotalFacts, r.Score.Categories[textbench.CatAbstention])
		if r.Score.AbstentionPending {
			fmt.Fprintln(out, "  Abstention credit pending human review.")
		}
		for _, phrase := range r.Score.ReviewPhrases {
			fmt.Fprintf(out, "  Check whether the response denies %q. A pass requires confirmed_denial=true.\n", phrase)
		}
		if r.Score.ReviewFigure {
			fmt.Fprintln(out, "  Verify the figure in the abstention reason against the source.")
		}
		for _, d := range r.Score.Disqualify {
			fmt.Fprintf(out, "  DISQUALIFIED: %s\n", d)
		}
		for _, c := range r.Score.Critical {
			fmt.Fprintf(out, "  critical: %s\n", c)
		}
	}

	fmt.Fprintf(out, "\nreview identifiers: manifest_sha256=%s attempt_sha256=%s repeat=%d attempt=%d\n", m.Digest, r.AttemptSHA256, r.Repeat, r.Attempts)
	if r.Status != textbench.RunCompleted {
		fmt.Fprintln(out, "\nhuman review: unavailable (no verified completion)")
	} else if r.HumanReview == nil {
		fmt.Fprintln(out, "\nhuman review: MISSING (manual review required before live qualification)")
	} else {
		hr := r.HumanReview
		fmt.Fprintf(out, "\nhuman review: verdict=%s reviewer=%s (citations=%v facts=%v owners_dates_figures=%v abstention=%v no_invented=%v)\n",
			hr.Verdict, hr.Reviewer, hr.CitationAccuracy, hr.FactualAccuracy, hr.AssignmentsDatesFigures, hr.AbstentionAppropriateness, hr.NoInventedFacts)
		if hr.ConfirmedDenial {
			fmt.Fprintln(out, "  Reviewer confirmed denial of flagged phrases.")
		}
		if hr.Notes != "" {
			fmt.Fprintf(out, "  notes: %s\n", hr.Notes)
		}
	}
	return nil
}
