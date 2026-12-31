package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// Package-internal test hooks used by deterministic PostgreSQL serialization
// tests to pause transactions while holding the parent audio_transcriptions
// FOR UPDATE lock. Always nil in production.
var (
	testHookBeforeTerminalLocalRemove func(tx *sqlx.Tx, audioID, jobID string)
	testHookBeforeLocalRetryCommit    func(tx *sqlx.Tx, audioID string)
)

// supportedLocalAudioUploadExts mirrors the upload extensions accepted by the
// direct audio upload handler so local cleanup never deletes arbitrary files.
var supportedLocalAudioUploadExts = map[string]bool{
	".mp3":  true,
	".wav":  true,
	".caf":  true,
	".m4a":  true,
	".mp4":  true,
	".mov":  true,
	".qta":  true,
	".aac":  true,
	".ogg":  true,
	".flac": true,
	".webm": true,
}

func isTrustedLocalAudioFilename(name string) bool {
	if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, `/\`) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(name))
	if !supportedLocalAudioUploadExts[ext] {
		return false
	}
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	id, err := uuid.Parse(stem)
	return err == nil && id.String() == stem
}

// trustedLocalAudioSourcePath returns the cleaned path only when candidate
// matches the exact server-generated direct-upload temp file for
// expectedFilename inside os.TempDir() and points to a regular file (never a
// symlink, directory, or arbitrary path from the database).
func trustedLocalAudioSourcePath(candidate, expectedFilename string) (string, bool) {
	if !isTrustedLocalAudioFilename(expectedFilename) {
		return "", false
	}
	if candidate == "" || !filepath.IsAbs(candidate) {
		return "", false
	}
	cleanCandidate := filepath.Clean(candidate)
	if cleanCandidate != candidate {
		return "", false
	}
	expectedPath := filepath.Join(filepath.Clean(os.TempDir()), expectedFilename)
	if cleanCandidate != expectedPath {
		return "", false
	}
	info, err := os.Lstat(cleanCandidate)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Could not inspect local audio source: %v", err)
		}
		return "", false
	}
	if !info.Mode().IsRegular() {
		return "", false
	}
	return cleanCandidate, true
}

type localAudioSource struct {
	Filename string `db:"filename"`
	Path     string `db:"path"`
}

// Include stopped jobs. Stop preserves the source for the recording owner.
func collectLocalAudioSources(ctx context.Context, tx *sqlx.Tx, audioID, expectedFilename string) ([]localAudioSource, error) {
	var uploads []localAudioSource
	err := tx.SelectContext(ctx, &uploads, `
		SELECT DISTINCT $2::text AS filename, payload->>'temp_file_path' AS path
		FROM background_jobs
		WHERE job_type = 'audio_transcription'
		  AND resource_id = $1::uuid
		  AND COALESCE(payload->>'audio_s3_key', '') = ''
		  AND COALESCE(payload->>'temp_file_path', '') <> ''`, audioID, expectedFilename)
	return uploads, err
}

// Only inspect or remove files after the authorized deletion has committed.
func cleanupTrustedLocalAudioSources(uploads []localAudioSource) {
	for _, upload := range uploads {
		path, ok := trustedLocalAudioSourcePath(upload.Path, upload.Filename)
		if !ok {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("Could not remove local audio source: %v", err)
		}
	}
}

func nextLocalAudioSourceGeneration(ctx context.Context, tx *sqlx.Tx, audioID string) (int64, error) {
	var nextGen int64
	err := tx.GetContext(ctx, &nextGen, `
		SELECT COALESCE(MAX(
			CASE
				WHEN COALESCE(payload->>'local_source_generation', '') ~ '^[0-9]+$'
				THEN (payload->>'local_source_generation')::bigint
				ELSE 0
			END
		), 0) + 1
		FROM background_jobs
		WHERE job_type = 'audio_transcription'
		  AND resource_id = $1::uuid`, audioID)
	return nextGen, err
}

// CleanupTerminalLocalAudioSource removes the trusted direct-upload local
// audio file for a specific terminal audio_transcription attempt only while
// holding the same parent audio_transcriptions FOR UPDATE lock used by
// PrepareLocalAudioRetranscriptionForActor.
//
// Serializing under the parent row lock guarantees two-way safety:
//   - If retry admission acquired the lock first, it committed a replacement
//     attempt with a higher generation (and/or active status), so this cleanup
//     leaves the accepted local bytes intact — even if the replacement was
//     subsequently stopped, failed, or completed.
//   - If cleanup acquires the lock first, it removes the trusted regular file
//     before releasing the lock, so a waiting retry sees the file missing and
//     rolls back cleanly with ErrLocalAudioSourceUnavailable.
//
// On any invalid input, S3-backed item, non-terminal or superseded attempt,
// untrusted path, or database error, this function fails safely without
// deleting any file.
func (db *DB) CleanupTerminalLocalAudioSource(ctx context.Context, audioID, jobID string) (bool, error) {
	if db == nil || db.DB == nil {
		return false, nil
	}
	if _, err := uuid.Parse(audioID); err != nil {
		return false, nil
	}
	if _, err := uuid.Parse(jobID); err != nil {
		return false, nil
	}

	// database/sql rolls back automatically when the Begin context ends.
	// Let the caller cancel pool acquisition and each query, but keep the
	// row lock until the filesystem operation finishes, even if the deadline
	// expires between the last check and Remove.
	txCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	tx, err := db.BeginTxx(txCtx, nil)
	stop()
	if err != nil {
		return false, fmt.Errorf("begin terminal local audio cleanup: %w", err)
	}
	defer tx.Rollback()

	var parent struct {
		Filename   string `db:"filename"`
		AudioS3Key string `db:"audio_s3_key"`
		Status     string `db:"status"`
		Stage      string `db:"processing_stage"`
	}
	err = tx.GetContext(ctx, &parent, `
		SELECT filename,
		       COALESCE(audio_s3_key, '') AS audio_s3_key,
		       status, COALESCE(processing_stage, '') AS processing_stage
		FROM audio_transcriptions
		WHERE id = $1::uuid
		FOR UPDATE`, audioID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock audio parent for local source cleanup: %w", err)
	}
	if parent.AudioS3Key != "" {
		return false, nil
	}
	// Only an unusable source is disposable on failure. A save outage,
	// exhausted retry budget or Stop can also leave the parent failed.
	if parent.Status != "completed" && !(parent.Status == "failed" && parent.Stage == "invalid_source") {
		return false, nil
	}

	var attempt struct {
		Status       string    `db:"status"`
		AudioS3Key   string    `db:"audio_s3_key"`
		TempFilePath string    `db:"temp_file_path"`
		Generation   int64     `db:"generation"`
		CreatedAt    time.Time `db:"created_at"`
	}
	err = tx.GetContext(ctx, &attempt, `
		SELECT status,
		       COALESCE(payload->>'audio_s3_key', '') AS audio_s3_key,
		       COALESCE(payload->>'temp_file_path', '') AS temp_file_path,
		       CASE
		           WHEN COALESCE(payload->>'local_source_generation', '') ~ '^[0-9]+$'
		           THEN (payload->>'local_source_generation')::bigint
		           ELSE 0
		       END AS generation,
		       created_at
		FROM background_jobs
		WHERE id = $1::uuid
		  AND resource_id = $2::uuid
		  AND job_type = 'audio_transcription'`, jobID, audioID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load terminal audio attempt for local source cleanup: %w", err)
	}
	if attempt.Status != parent.Status {
		return false, nil
	}
	if attempt.AudioS3Key != "" || attempt.TempFilePath == "" {
		return false, nil
	}

	var superseded bool
	err = tx.GetContext(ctx, &superseded, `
		SELECT EXISTS (
			SELECT 1
			FROM background_jobs
			WHERE resource_id = $1::uuid
			  AND job_type = 'audio_transcription'
			  AND id <> $2::uuid
			  AND (
			      status IN ('queued', 'running')
			      OR (
			          CASE
			              WHEN COALESCE(payload->>'local_source_generation', '') ~ '^[0-9]+$'
			              THEN (payload->>'local_source_generation')::bigint
			              ELSE 0
			          END
			      ) > $3::bigint
			      OR (
			          (
			              CASE
			                  WHEN COALESCE(payload->>'local_source_generation', '') ~ '^[0-9]+$'
			                  THEN (payload->>'local_source_generation')::bigint
			                  ELSE 0
			              END
			          ) = $3::bigint
			          AND created_at >= $4
			      )
			  )
		)`, audioID, jobID, attempt.Generation, attempt.CreatedAt)
	if err != nil {
		return false, fmt.Errorf("check replacement attempts before local source cleanup: %w", err)
	}
	if superseded {
		return false, nil
	}

	trustedPath, ok := trustedLocalAudioSourcePath(attempt.TempFilePath, parent.Filename)
	if !ok {
		return false, nil
	}

	if hook := testHookBeforeTerminalLocalRemove; hook != nil {
		hook(tx, audioID, jobID)
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := os.Remove(trustedPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("remove terminal local audio source: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit terminal local audio cleanup: %w", err)
	}
	return true, nil
}
