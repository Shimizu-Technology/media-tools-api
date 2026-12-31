// Package textbench compares text routes (summary, title, item Q&A, and
// collection Q&A) offline on identical checked text excerpts, independent of
// speech transcription.
//
// It follows the same isolation and fail-closed conventions as
// internal/benchmark:
//   - No imports of live server, worker, database, or provider packages.
//   - No network imports or live provider adapters in this build.
//   - Every manifest is SHA-256 digest-pinned and refuses unknown fields.
//   - Every source excerpt and reference file is SHA-256 pinned, and recorded
//     outputs must match the exact source and prompt digests to prove
//     comparable inputs across routes.
//   - Automated lexical and citation screening can reject bad outputs, but
//     never proves factuality on its own; human review verdicts are required
//     before a live candidate can be considered complete.
//   - Synthetic evidence is always labeled and never produces a production
//     route recommendation.
package textbench

import "errors"

// Refusal reasons. Callers and tests check these with errors.Is.
var (
	ErrManifestPin       = errors.New("text benchmark manifest digest does not match the reviewed pin")
	ErrManifestInvalid   = errors.New("text benchmark manifest is invalid")
	ErrManifestExpired   = errors.New("text benchmark manifest approval has expired")
	ErrNetworkDisabled   = errors.New("network access is disabled; no live text adapters in this build")
	ErrHeldOutSealed     = errors.New("held-out split is sealed; pass the explicit unseal flag")
	ErrCaseNotApproved   = errors.New("text benchmark case is not approved")
	ErrInputFingerprint  = errors.New("text benchmark source or reference fingerprint mismatch")
	ErrComparableInputs  = errors.New("recorded output does not match the pinned case source or prompt digest")
	ErrVersionUnpinned   = errors.New("text candidate version is not pinned")
	ErrUnknownCost       = errors.New("cost is unknown or invalid")
	ErrHumanReviewNeeded = errors.New("human review is missing or incomplete")
)
