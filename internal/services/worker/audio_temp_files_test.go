package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func TestAudioAttemptWorkspaceIsolatesSameHostReclaimedDownloads(t *testing.T) {
	rootDir := t.TempDir()
	const audioID = "audio-same-host-reclaim-148"

	attemptA := newAudioAttemptWorkspace(rootDir, audioID)
	attemptB := newAudioAttemptWorkspace(rootDir, audioID)

	download := func(content string) func(context.Context, string, string) error {
		return func(_ context.Context, _ string, dst string) error {
			return os.WriteFile(dst, []byte(content), 0o600)
		}
	}

	pathA, err := attemptA.downloadSource(context.Background(), "recording.m4a", "audio/key", download("attempt-a-bytes"))
	if err != nil {
		t.Fatalf("attemptA.downloadSource() error = %v", err)
	}
	pathB, err := attemptB.downloadSource(context.Background(), "recording.m4a", "audio/key", download("attempt-b-bytes"))
	if err != nil {
		t.Fatalf("attemptB.downloadSource() error = %v", err)
	}
	if pathA == pathB {
		t.Fatalf("same-host reclaimed attempts collided on download path %q", pathA)
	}
	if filepath.Ext(pathA) != ".m4a" || filepath.Ext(pathB) != ".m4a" {
		t.Fatalf("expected .m4a extension preserved, got %q and %q", pathA, pathB)
	}

	transcodeA, err := attemptA.transcodePath()
	if err != nil {
		t.Fatalf("attemptA.transcodePath() error = %v", err)
	}
	transcodeB, err := attemptB.transcodePath()
	if err != nil {
		t.Fatalf("attemptB.transcodePath() error = %v", err)
	}
	if transcodeA == transcodeB {
		t.Fatalf("same-host reclaimed attempts collided on transcode path %q", transcodeA)
	}

	chunkA := filepath.Join(filepath.Dir(transcodeA), "prepared.whisper.part-0000.mp3")
	chunkB := filepath.Join(filepath.Dir(transcodeB), "prepared.whisper.part-0000.mp3")
	for path, body := range map[string]string{
		transcodeA: "transcode-a",
		transcodeB: "transcode-b",
		chunkA:     "chunk-a",
		chunkB:     "chunk-b",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	// Stale attempt A exits and cleans up its own workspace.
	attemptA.Cleanup()

	for _, removed := range []string{pathA, transcodeA, chunkA} {
		if _, err := os.Stat(removed); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale attempt file %q to be removed, stat err = %v", removed, err)
		}
	}
	for path, want := range map[string]string{
		pathB:      "attempt-b-bytes",
		transcodeB: "transcode-b",
		chunkB:     "chunk-b",
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reclaimed attempt B file %q damaged by stale cleanup: %v", path, err)
		}
		if string(got) != want {
			t.Fatalf("reclaimed attempt B file %q = %q, want %q", path, string(got), want)
		}
	}

	// Current attempt B finishes and cleans up cleanly.
	attemptB.Cleanup()
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", rootDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected temp root to be empty after both cleanups, found %d entries", len(entries))
	}
}

func TestAudioAttemptWorkspaceCleansUpFailedDownloadAndAllowsRetry(t *testing.T) {
	rootDir := t.TempDir()
	const audioID = "audio-failed-download-148"

	attemptA := newAudioAttemptWorkspace(rootDir, audioID)
	var partialPath string
	_, err := attemptA.downloadSource(context.Background(), "memo", "audio/key", func(_ context.Context, _ string, dst string) error {
		partialPath = dst
		if writeErr := os.WriteFile(dst, []byte("partial-download"), 0o600); writeErr != nil {
			return writeErr
		}
		return errors.New("connection reset by peer")
	})
	if err == nil {
		t.Fatal("expected downloadSource error, got nil")
	}
	if filepath.Ext(partialPath) != ".webm" {
		t.Fatalf("expected default .webm extension for extensionless filename, got %q", partialPath)
	}

	attemptA.Cleanup()
	if _, statErr := os.Stat(partialPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected partial failed download %q to be removed, stat err = %v", partialPath, statErr)
	}
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", rootDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected temp root to be empty after failed download cleanup, found %d entries", len(entries))
	}

	attemptB := newAudioAttemptWorkspace(rootDir, audioID)
	pathB, err := attemptB.downloadSource(context.Background(), "memo.wav", "audio/key", func(_ context.Context, _ string, dst string) error {
		return os.WriteFile(dst, []byte("complete-download"), 0o600)
	})
	if err != nil {
		t.Fatalf("retry attemptB.downloadSource() error = %v", err)
	}
	got, err := os.ReadFile(pathB)
	if err != nil || string(got) != "complete-download" {
		t.Fatalf("retry download read = (%q, %v), want complete-download", string(got), err)
	}
	attemptB.Cleanup()
}

func TestAudioAttemptWorkspacePreservesSharedLocalSourceAcrossLostLease(t *testing.T) {
	uploadDir := t.TempDir()
	rootDir := t.TempDir()
	sharedPath := filepath.Join(uploadDir, "accepted-local-upload.wav")
	if err := os.WriteFile(sharedPath, []byte("accepted-audio-bytes"), 0o600); err != nil {
		t.Fatalf("write shared local source: %v", err)
	}

	attemptA := newAudioAttemptWorkspace(rootDir, "audio-local-upload-148")
	attemptB := newAudioAttemptWorkspace(rootDir, "audio-local-upload-148")

	if !attemptA.useLocalSource(sharedPath) {
		t.Fatal("attemptA.useLocalSource() = false, want true")
	}
	if attemptA.sourcePath != sharedPath {
		t.Fatalf("attemptA.sourcePath = %q, want %q (no copy)", attemptA.sourcePath, sharedPath)
	}
	// Using a local source directly should not eagerly create a scratch dir or copy the file.
	if entries, err := os.ReadDir(rootDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected no scratch dir before derived work, entries=%d err=%v", len(entries), err)
	}

	if !attemptB.useLocalSource(sharedPath) {
		t.Fatal("attemptB.useLocalSource() = false, want true")
	}

	transcodeA, err := attemptA.transcodePath()
	if err != nil {
		t.Fatalf("attemptA.transcodePath() error = %v", err)
	}
	transcodeB, err := attemptB.transcodePath()
	if err != nil {
		t.Fatalf("attemptB.transcodePath() error = %v", err)
	}
	if transcodeA == transcodeB {
		t.Fatalf("derived transcodes collided for shared local upload: %q", transcodeA)
	}
	if filepath.Dir(transcodeA) == uploadDir || filepath.Dir(transcodeB) == uploadDir {
		t.Fatalf("derived transcodes must not be written into shared upload dir %q", uploadDir)
	}
	if err := os.WriteFile(transcodeA, []byte("derived-a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcodeB, []byte("derived-b"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Attempt A loses its lease and cleans up only its own derived workspace.
	attemptA.Cleanup()

	if _, err := os.Stat(transcodeA); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale derived transcode %q to be removed, err = %v", transcodeA, err)
	}
	gotShared, err := os.ReadFile(sharedPath)
	if err != nil || string(gotShared) != "accepted-audio-bytes" {
		t.Fatalf("shared accepted local source damaged after stale cleanup: (%q, %v)", string(gotShared), err)
	}
	gotDerivedB, err := os.ReadFile(transcodeB)
	if err != nil || string(gotDerivedB) != "derived-b" {
		t.Fatalf("attempt B derived transcode damaged after stale cleanup: (%q, %v)", string(gotDerivedB), err)
	}

	// Attempt B completes under its lease and removes the shared source plus its workspace.
	attemptB.RemoveSharedLocalSource()
	attemptB.Cleanup()

	if _, err := os.Stat(sharedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected shared local source %q to be removed on terminal completion, err = %v", sharedPath, err)
	}
	if entries, err := os.ReadDir(rootDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected empty temp root after terminal cleanup, entries=%d err=%v", len(entries), err)
	}
}

func TestCleanupTerminalLocalAudioSource(t *testing.T) {
	dir := t.TempDir()
	localPath := filepath.Join(dir, "terminal-local.wav")
	if err := os.WriteFile(localPath, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}

	payload, err := json.Marshal(AudioPayload{AudioID: "audio-1", TempFilePath: localPath})
	if err != nil {
		t.Fatal(err)
	}
	cleanupTerminalLocalAudioSource(payload)
	if _, err := os.Stat(localPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected local source %q to be removed on verified terminal failure, err = %v", localPath, err)
	}

	// Malformed or empty payloads are safe no-ops.
	cleanupTerminalLocalAudioSource(nil)
	cleanupTerminalLocalAudioSource([]byte("{not-json"))
}

func TestWakeAfterAudioPublicationSignalsWithoutReenqueue(t *testing.T) {
	pool := NewPool(1, 1, nil, nil, nil)
	var enqueueCalls atomic.Int32
	pool.enqueueBackgroundJob = func(context.Context, string, string, []byte) (bool, error) {
		enqueueCalls.Add(1)
		return true, nil
	}

	pool.wakeAfterAudioPublication()

	if got := enqueueCalls.Load(); got != 0 {
		t.Fatalf("wakeAfterAudioPublication() called enqueueBackgroundJob %d times, want 0", got)
	}
	select {
	case <-pool.wake:
	default:
		t.Fatal("wakeAfterAudioPublication() did not signal worker wake channel")
	}
}

func TestWakeAfterAudioPublicationDoesNotResurrectDeletedFormattingJob(t *testing.T) {
	pool := NewPool(1, 1, nil, nil, nil)
	var enqueueCalls atomic.Int32
	pool.enqueueBackgroundJob = func(context.Context, string, string, []byte) (bool, error) {
		enqueueCalls.Add(1)
		return true, nil
	}
	claims := make(chan int, 4)
	var claimCount atomic.Int32
	// Simulate a deleted item whose formatting job was revoked before the
	// post-publication wake arrives: claiming from the durable queue yields nil.
	pool.claimBackgroundJob = func(context.Context, string, time.Duration) (*models.BackgroundJob, error) {
		claims <- int(claimCount.Add(1))
		return nil, nil
	}

	pool.Start()
	t.Cleanup(pool.Stop)

	select {
	case <-claims:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("worker did not perform initial startup claim")
	}

	pool.wakeAfterAudioPublication()

	select {
	case <-claims:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("worker did not wake after audio publication")
	}

	if got := enqueueCalls.Load(); got != 0 {
		t.Fatalf("post-publication wake re-enqueued %d job(s) after deletion, want 0", got)
	}
}
