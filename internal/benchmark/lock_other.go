//go:build !(darwin || linux || freebsd || netbsd || openbsd)

package benchmark

import (
	"os"
	"time"
)

// Without a tested cross-process lock the ledger cannot guarantee the cap, so
// it refuses to operate (fail closed).
func lockFile(*os.File, time.Duration) error { return ErrLedgerUnavailable }

func unlockFile(*os.File) error { return nil }
