// Package benchmark compares transcription candidates offline and guards any
// future billable trial behind a durable, trial-wide budget.
//
// It is deliberately isolated from the live application: nothing here imports
// the server, worker, database or provider clients, and nothing in the live
// application imports this package. Provider integrations are separate, later
// work; this build only replays recorded fixture outputs.
//
// The pieces, in the order a run uses them:
//
//   - manifest.go: a reviewed, digest-pinned manifest names the trial, the
//     approved sample fingerprints, the pinned candidate versions, endpoints,
//     prices, the budget and the predeclared scoring. Anything not in it is
//     refused.
//   - ledger.go: an append-only, hash-chained journal on local disk, guarded by
//     an exclusive file lock, reserves a conservative worst-case amount before
//     each billable attempt. It is shared by every process of the trial and
//     survives crashes, retries and manifest revisions.
//   - gate.go: the only path to the network. It is closed unless the manifest is
//     live, the operator explicitly allowed network access, and the sample,
//     destination, version, price, balance and ledger reservation all check
//     out. Each permit opens exactly one request to one host.
//   - score.go, run.go, report.go: offline scoring against human-checked
//     reference excerpts, with a sealed held-out split and an explicit label for
//     synthetic versus live evidence.
//
// Go note for readers coming from JS or Ruby: errors are values. Most functions
// here return (result, error), and callers must check the error before using
// the result. The sentinel errors below let callers (and tests) ask "why was
// this refused?" with errors.Is instead of comparing strings.
package benchmark

import "errors"

// Refusal reasons. Every refusal wraps one of these so callers can branch on
// the reason with errors.Is.
var (
	ErrManifestPin         = errors.New("manifest digest does not match the reviewed pin")
	ErrManifestInvalid     = errors.New("manifest is invalid")
	ErrManifestExpired     = errors.New("manifest approval has expired")
	ErrStaleManifest       = errors.New("manifest revision is stale or conflicts with the trial ledger")
	ErrSampleNotApproved   = errors.New("sample is not approved")
	ErrSampleFingerprint   = errors.New("sample fingerprint does not match the manifest")
	ErrDestinationRefused  = errors.New("destination is not approved for this sample or candidate")
	ErrVersionUnpinned     = errors.New("candidate version is not pinned")
	ErrOffline             = errors.New("manifest is offline; network dispatch is refused")
	ErrNetworkDisabled     = errors.New("network access is disabled")
	ErrUnknownCost         = errors.New("cost is unknown; refusing to dispatch")
	ErrUnknownBalance      = errors.New("account balance is unknown; refusing to dispatch")
	ErrInsufficientBalance = errors.New("account balance is below the worst-case reservation")
	ErrOverCap             = errors.New("reservation exceeds the remaining trial allowance")
	ErrLedgerUnavailable   = errors.New("trial ledger is unavailable")
	ErrLedgerCorrupt       = errors.New("trial ledger failed verification")
	ErrLedgerBusy          = errors.New("trial ledger lock was not acquired in time")
	ErrCapMismatch         = errors.New("budget cap differs from the cap recorded for this trial")
	ErrApprovalConflict    = errors.New("approval reference conflicts with recorded trial budget")
	ErrDuplicateOperation  = errors.New("operation attempt was already reserved")
	ErrAmbiguousPrior      = errors.New("a prior attempt is unresolved or ambiguous; no automatic replay")
	ErrAttemptLimit        = errors.New("operation exceeded its attempt limit")
	ErrExpiredReservation  = errors.New("reservation lease expired; it stays counted against the cap")
	ErrUnknownReservation  = errors.New("reservation not found")
	ErrTrialFrozen         = errors.New("trial is frozen after an overrun")
	ErrPermitInvalid       = errors.New("network permit is missing, expired, reused or for another host")
	ErrHeldOutSealed       = errors.New("held-out split is sealed; pass the explicit unseal flag")
)
