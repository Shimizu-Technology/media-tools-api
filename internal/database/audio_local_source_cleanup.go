package database

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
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
	_, err := uuid.Parse(stem)
	return err == nil
}

// trustedLocalAudioSourcePath returns the cleaned path only when candidate
// matches the exact server-generated direct-upload temp file for
// expectedFilename inside os.TempDir() and points to a regular file (never a
// symlink, directory, or arbitrary path from the database).
func trustedLocalAudioSourcePath(candidate, expectedFilename string) (string, bool) {
	if !isTrustedLocalAudioFilename(expectedFilename) {
		return "", false
	}
	candidate = strings.TrimSpace(candidate)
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
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return cleanCandidate, true
}

// collectLocalAudioSourcesForDelete captures exact trusted local upload paths
// recorded in durable background_jobs rows inside the same deletion transaction.
// It covers queued, running, and already-stopped jobs for local-only uploads.
func collectLocalAudioSourcesForDelete(
	ctx context.Context,
	tx *sqlx.Tx,
	audioID, expectedFilename string,
) ([]string, error) {
	if !isTrustedLocalAudioFilename(expectedFilename) {
		return nil, nil
	}
	var rawPaths []string
	if err := tx.SelectContext(ctx, &rawPaths, `
		SELECT DISTINCT payload->>'temp_file_path'
		FROM background_jobs
		WHERE job_type = 'audio_transcription'
		  AND resource_id = $1::uuid
		  AND COALESCE(payload->>'audio_s3_key', '') = ''
		  AND COALESCE(payload->>'temp_file_path', '') <> ''`,
		audioID,
	); err != nil {
		return nil, err
	}
	if len(rawPaths) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(rawPaths))
	trusted := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		path, ok := trustedLocalAudioSourcePath(raw, expectedFilename)
		if !ok {
			continue
		}
		if _, dup := seen[path]; dup {
			continue
		}
		seen[path] = struct{}{}
		trusted = append(trusted, path)
	}
	return trusted, nil
}

// cleanupTrustedLocalAudioSources removes previously validated local upload
// files after the authorized deletion transaction has committed.
func cleanupTrustedLocalAudioSources(paths []string) {
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("Warning: failed to inspect local audio source %s: %v", path, err)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("Warning: failed to remove local audio source %s: %v", path, err)
		}
	}
}
