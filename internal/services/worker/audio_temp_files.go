package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// audioSourceDownloadTimeout fits the 2 GB limit at about 1.2 MB/s, far below
// what the server normally gets from storage.
const audioSourceDownloadTimeout = 30 * time.Minute

// audioAttemptWorkspace owns the per-attempt scratch directory for an audio
// transcription claim so same-host reclaimed or overlapping attempts never
// overwrite or unlink each other's downloaded source, transcodes, or chunks.
//
// When a job uses a direct local upload (no S3 copy), the workspace reads that
// accepted source in place without copying it and never removes it during
// Cleanup. Callers remove a shared local source only through
// Pool.cleanupTerminalLocalAudioSource, which serializes removal under the
// parent audio_transcriptions lock for the specific terminal attempt.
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
//
// The storage client does not limit how long a body may take, and a claimed
// transcription job has no overall deadline: its heartbeat renews the lease for as
// long as it runs. The limit here stops a stalled transfer from holding a worker
// forever. The deadline error is retryable.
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
	downloadCtx, cancel := context.WithTimeout(ctx, audioSourceDownloadTimeout)
	defer cancel()
	if err := download(downloadCtx, s3Key, dst); err != nil {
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

// hasSharedLocalSource reports whether this workspace bound a direct local
// upload in place (not an attempt-owned downloaded S3 copy).
func (w *audioAttemptWorkspace) hasSharedLocalSource() bool {
	return w.sharedLocalSource != "" && !w.ownsSource
}

// hasLocalAudioSourcePayload reports whether a durable audio_transcription job
// payload refers to a direct local upload with no durable S3 source.
func hasLocalAudioSourcePayload(payloadJSON []byte) bool {
	if len(payloadJSON) == 0 {
		return false
	}
	var payload AudioPayload
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		return false
	}
	return payload.AudioS3Key == "" && payload.TempFilePath != ""
}

// cleanupTerminalLocalAudioSource serializes removal of a direct local upload
// against concurrent retry admission under the parent audio_transcriptions lock
// for this specific terminal background job. It fails safely without deleting
// any file when database verification is unavailable or fails.
func (p *Pool) cleanupTerminalLocalAudioSource(ctx context.Context, audioID, jobID string) {
	if p == nil || p.db == nil || audioID == "" || jobID == "" {
		return
	}
	if _, err := p.db.CleanupTerminalLocalAudioSource(ctx, audioID, jobID); err != nil {
		log.Printf("⚠️  Could not clean up terminal local audio source for %s (job %s): %v", audioID, jobID, err)
	}
}
