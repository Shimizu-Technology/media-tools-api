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
func collectLocalAudioSourcesForDelete(ctx context.Context, tx *sqlx.Tx, audioID, expectedFilename string) ([]localAudioSource, error) {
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
