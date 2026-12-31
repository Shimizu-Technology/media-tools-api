package database

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/google/uuid"
)

func TestTrustedLocalAudioSourcePathValidation(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)

	validName := uuid.NewString() + ".wav"
	validPath := filepath.Join(os.TempDir(), validName)
	if err := os.WriteFile(validPath, []byte("synthetic audio"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, ok := trustedLocalAudioSourcePath(validPath, validName)
	if !ok || got != validPath {
		t.Fatalf("trustedLocalAudioSourcePath(valid) = (%q, %v), want (%q, true)", got, ok, validPath)
	}

	// Reject symlink in TempDir pointing to a regular file outside TempDir.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkName := uuid.NewString() + ".mp3"
	symlinkPath := filepath.Join(os.TempDir(), symlinkName)
	if err := os.Symlink(outsideFile, symlinkPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := trustedLocalAudioSourcePath(symlinkPath, symlinkName); ok {
		t.Fatal("accepted symlink as trusted local audio source")
	}

	// Reject directory in TempDir matching UUID+ext pattern.
	dirName := uuid.NewString() + ".m4a"
	dirPath := filepath.Join(os.TempDir(), dirName)
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, ok := trustedLocalAudioSourcePath(dirPath, dirName); ok {
		t.Fatal("accepted directory as trusted local audio source")
	}

	// Reject nested subdirectory, traversal, arbitrary path, mismatched filename,
	// non-UUID filename, and unsupported extension.
	subDir := filepath.Join(os.TempDir(), "nested")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	nestedPath := filepath.Join(subDir, validName)
	if err := os.WriteFile(nestedPath, []byte("nested"), 0o600); err != nil {
		t.Fatal(err)
	}

	badExtName := uuid.NewString() + ".sh"
	badExtPath := filepath.Join(os.TempDir(), badExtName)
	if err := os.WriteFile(badExtPath, []byte("#!/bin/sh"), 0o600); err != nil {
		t.Fatal(err)
	}

	nonUUIDName := "not-a-uuid.wav"
	nonUUIDPath := filepath.Join(os.TempDir(), nonUUIDName)
	if err := os.WriteFile(nonUUIDPath, []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		candidate string
		expected  string
	}{
		{"empty", "", validName},
		{"extra whitespace", validPath + " ", validName},
		{"relative", validName, validName},
		{"traversal", filepath.Clean(os.TempDir()) + "/nested/../" + validName, validName},
		{"nested subdir", nestedPath, validName},
		{"outside dir", outsideFile, validName},
		{"mismatched filename", validPath, uuid.NewString() + ".wav"},
		{"unsupported ext", badExtPath, badExtName},
		{"non-uuid filename", nonUUIDPath, nonUUIDName},
		{"filename with slash", validPath, "../" + validName},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if path, ok := trustedLocalAudioSourcePath(tc.candidate, tc.expected); ok {
				t.Fatalf("trustedLocalAudioSourcePath(%q, %q) = (%q, true), want false", tc.candidate, tc.expected, path)
			}
		})
	}
}

func TestCleanupTrustedLocalAudioSourcesOnlyRemovesRegularFiles(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)

	target := filepath.Join(os.TempDir(), uuid.NewString()+".wav")
	if err := os.WriteFile(target, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "protected.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(os.TempDir(), uuid.NewString()+".wav")
	if err := os.Symlink(outside, symlink); err != nil {
		t.Fatal(err)
	}

	cleanupTrustedLocalAudioSources([]localAudioSource{
		{Filename: filepath.Base(target), Path: target},
		{Filename: filepath.Base(symlink), Path: symlink},
		{Filename: filepath.Base(target), Path: filepath.Join(os.TempDir(), "missing.wav")},
	})

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("expected trusted target to be removed, stat err = %v", err)
	}
	if _, err := os.Lstat(symlink); err != nil {
		t.Fatalf("expected symlink not to be removed, lstat err = %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("expected symlink target outside TempDir to survive, stat err = %v", err)
	}
}

func TestIsAutomaticOrTitleOnlyAudioSummaryPayload(t *testing.T) {
	if isAutomaticOrTitleOnlyAudioSummaryPayload(nil) {
		t.Fatal("nil payload must not be automatic")
	}
	if isAutomaticOrTitleOnlyAudioSummaryPayload([]byte(`{}`)) {
		t.Fatal("empty JSON must not be automatic")
	}
	if isAutomaticOrTitleOnlyAudioSummaryPayload([]byte(`{not-json`)) {
		t.Fatal("invalid JSON must not be automatic")
	}
	if !isAutomaticOrTitleOnlyAudioSummaryPayload([]byte(`{"automatic":true}`)) {
		t.Fatal("automatic=true should be detected")
	}
	if !isAutomaticOrTitleOnlyAudioSummaryPayload([]byte(`{"title_only":true}`)) {
		t.Fatal("title_only=true should be detected")
	}
}

func TestPrepareLocalAudioRetranscriptionValidation(t *testing.T) {
	var db DB
	owner := uuid.NewString()
	if _, ok, err := db.PrepareLocalAudioRetranscriptionForActor(context.Background(), nil, &owner, nil); err == nil || ok {
		t.Fatalf("nil audio = (%v, %v), want error", ok, err)
	}
	at := &models.AudioTranscription{ID: uuid.NewString(), Status: "pending"}
	if _, ok, err := db.PrepareLocalAudioRetranscriptionForActor(context.Background(), at, nil, nil); err == nil || ok {
		t.Fatalf("missing actor = (%v, %v), want error", ok, err)
	}
}

func TestCleanupTerminalLocalAudioSourceValidation(t *testing.T) {
	ctx := context.Background()
	validID := uuid.NewString()

	var nilDB *DB
	if removed, err := nilDB.CleanupTerminalLocalAudioSource(ctx, validID, validID); err != nil || removed {
		t.Fatalf("nil DB = (%v, %v), want (false, nil)", removed, err)
	}

	var zeroDB DB
	if removed, err := zeroDB.CleanupTerminalLocalAudioSource(ctx, validID, validID); err != nil || removed {
		t.Fatalf("zero DB = (%v, %v), want (false, nil)", removed, err)
	}
	if removed, err := zeroDB.CleanupTerminalLocalAudioSource(ctx, "", validID); err != nil || removed {
		t.Fatalf("empty audioID = (%v, %v), want (false, nil)", removed, err)
	}
	if removed, err := zeroDB.CleanupTerminalLocalAudioSource(ctx, "not-a-uuid", validID); err != nil || removed {
		t.Fatalf("invalid audioID = (%v, %v), want (false, nil)", removed, err)
	}
	if removed, err := zeroDB.CleanupTerminalLocalAudioSource(ctx, validID, ""); err != nil || removed {
		t.Fatalf("empty jobID = (%v, %v), want (false, nil)", removed, err)
	}
	if removed, err := zeroDB.CleanupTerminalLocalAudioSource(ctx, validID, "not-a-uuid"); err != nil || removed {
		t.Fatalf("invalid jobID = (%v, %v), want (false, nil)", removed, err)
	}
}
