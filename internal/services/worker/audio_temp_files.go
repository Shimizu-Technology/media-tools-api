package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// audioAttemptWorkspace owns the per-attempt scratch directory for an audio
// transcription claim so same-host reclaimed or overlapping attempts never
// overwrite or unlink each other's downloaded source, transcodes, or chunks.
//
// When a job uses a direct local upload (no S3 copy), the workspace reads that
// accepted source in place without copying it and never removes it during
// Cleanup. Callers remove a shared local source only after holding a verified
// lease-fenced terminal transition.
type audioAttemptWorkspace struct {
	rootDir           string
	audioID           string
	workDir           string
	sourcePath        string
	ownsSource        bool
	sharedLocalSource string
}

func newAudioAttemptWorkspace(rootDir, audioID string) *audioAttemptWorkspace {
	return &audioAttemptWorkspace{
		rootDir: rootDir,
		audioID: audioID,
	}
}

func audioAttemptTempPrefix(audioID string) string {
	var b strings.Builder
	b.WriteString("mta-audio-")
	written := 0
	for _, r := range audioID {
		if written >= 32 {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			written++
		}
	}
	if written > 0 {
		b.WriteByte('-')
	}
	return b.String()
}

func (w *audioAttemptWorkspace) ensureWorkDir() (string, error) {
	if w.workDir != "" {
		return w.workDir, nil
	}
	dir, err := os.MkdirTemp(w.rootDir, audioAttemptTempPrefix(w.audioID))
	if err != nil {
		return "", fmt.Errorf("create audio attempt temp dir: %w", err)
	}
	w.workDir = dir
	return dir, nil
}

// useLocalSource binds an existing direct local upload file in place without
// copying it. The workspace does not own this path, so Cleanup preserves it on
// lost lease, cancellation, stop, or retryable failure.
func (w *audioAttemptWorkspace) useLocalSource(localPath string) bool {
	if localPath == "" {
		return false
	}
	if _, err := os.Stat(localPath); err != nil {
		return false
	}
	w.sourcePath = localPath
	w.sharedLocalSource = localPath
	w.ownsSource = false
	return true
}

// downloadSource downloads the durable audio object into an isolated file
// inside this attempt's workDir. If download fails after creating a partial
// file, Cleanup still removes the entire workDir.
func (w *audioAttemptWorkspace) downloadSource(
	ctx context.Context,
	filename, s3Key string,
	download func(ctx context.Context, key, dst string) error,
) (string, error) {
	workDir, err := w.ensureWorkDir()
	if err != nil {
		return "", err
	}
	ext := filepath.Ext(filename)
	if ext == "" {
		ext = ".webm"
	}
	dst := filepath.Join(workDir, "source"+ext)
	if err := download(ctx, s3Key, dst); err != nil {
		return "", err
	}
	w.sourcePath = dst
	w.ownsSource = true
	return dst, nil
}

// transcodePath returns an attempt-isolated output path for Whisper transcoding.
// Because splitAudioForWhisper writes chunks next to its input, derived chunks
// automatically land inside the same isolated workDir.
func (w *audioAttemptWorkspace) transcodePath() (string, error) {
	workDir, err := w.ensureWorkDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(workDir, "prepared.whisper"+whisperPreparedExtension), nil
}

// Cleanup removes this attempt's isolated scratch directory (downloaded source,
// derived transcode, and chunk files). It never removes a shared local upload.
func (w *audioAttemptWorkspace) Cleanup() {
	if w.workDir != "" {
		_ = os.RemoveAll(w.workDir)
		w.workDir = ""
	}
}

// RemoveSharedLocalSource removes a direct local upload file once this attempt
// has verified terminal ownership under its job lease.
func (w *audioAttemptWorkspace) RemoveSharedLocalSource() {
	if w.sharedLocalSource != "" && !w.ownsSource {
		_ = os.Remove(w.sharedLocalSource)
		w.sharedLocalSource = ""
	}
}

func cleanupTerminalLocalAudioSource(payloadJSON []byte) {
	if len(payloadJSON) == 0 {
		return
	}
	var payload AudioPayload
	if err := json.Unmarshal(payloadJSON, &payload); err != nil || payload.TempFilePath == "" {
		return
	}
	_ = os.Remove(payload.TempFilePath)
}
