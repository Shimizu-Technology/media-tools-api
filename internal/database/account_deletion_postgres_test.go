package database

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func TestRequestAccountDeletionPurgesOwnedDataAndQueuesCleanup(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	providerID := "user_" + uuid.NewString()
	email := uuid.NewString() + "@example.com"
	ownedObjectKey := "audio/" + uuid.NewString() + ".m4a"
	pendingObjectKey := "audio/" + uuid.NewString() + ".m4a"

	var userID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash, name, clerk_id)
		VALUES ($1, '', 'Deletion Test', $2) RETURNING id`, email, providerID).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	var apiKeyID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO api_keys (key_hash, key_prefix, name, user_id)
		VALUES ($1, 'mta_test...', 'Deletion key', $2) RETURNING id`, uuid.NewString(), userID).Scan(&apiKeyID); err != nil {
		t.Fatalf("insert API key: %v", err)
	}

	var transcriptID, audioID, pdfID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO transcripts (youtube_url, youtube_id, status, user_id)
		VALUES ('https://example.com/video', $1, 'completed', $2) RETURNING id`, uuid.NewString()[:12], userID).Scan(&transcriptID); err != nil {
		t.Fatalf("insert transcript: %v", err)
	}
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions (
			filename, original_name, status, audio_s3_key, api_key_id
		) VALUES ('owned.m4a', 'owned.m4a', 'completed', $1, $2)
		RETURNING id`, ownedObjectKey, apiKeyID).Scan(&audioID); err != nil {
		t.Fatalf("insert audio: %v", err)
	}
	if err := db.QueryRowContext(ctx, `
		INSERT INTO pdf_extractions (filename, original_name, user_id)
		VALUES ('owned.pdf', 'owned.pdf', $1) RETURNING id`, userID).Scan(&pdfID); err != nil {
		t.Fatalf("insert PDF: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO audio_upload_sessions (
			object_key, original_name, size_bytes, user_id, expires_at
		) VALUES ($1, 'pending.m4a', 100, $2, NOW() + INTERVAL '7 days')`, pendingObjectKey, userID); err != nil {
		t.Fatalf("insert upload session: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections (name, user_id) VALUES ('Owned', $1)`, userID); err != nil {
		t.Fatalf("insert owned collection: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO workspace_items (user_id, item_type, item_id) VALUES ($1, 'audio', $2)`, userID, audioID); err != nil {
		t.Fatalf("insert owned workspace item: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO media_item_preferences (user_id, item_type, item_id) VALUES ($1, 'audio', $2)`, userID, audioID); err != nil {
		t.Fatalf("insert owned preference: %v", err)
	}
	var reportID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO ai_content_reports (
			target_type, target_id, subject_type, subject_id,
			user_id, category, content_snapshot
		) VALUES ('audio_summary', $1, 'audio', $1, $2, 'other', '{"summary_text":"Reported output"}')
		RETURNING id`, audioID, userID).Scan(&reportID); err != nil {
		t.Fatalf("insert AI content report: %v", err)
	}

	if _, err := db.Exec(`INSERT INTO background_jobs(job_type,resource_id) VALUES('audio_waveform',$1)`, audioID); err != nil {
		t.Fatal(err)
	}

	// A pending direct upload can be owned through an API key. Account
	// deletion purges its queue row, so no later worker can remove the file.
	t.Setenv("TMPDIR", t.TempDir())
	name := uuid.NewString() + ".wav"
	path := filepath.Join(os.TempDir(), name)
	if err := os.WriteFile(path, []byte("synthetic local upload"), 0600); err != nil {
		t.Fatal(err)
	}
	local := &models.AudioTranscription{
		Filename: name, OriginalName: "memo.wav", Status: "pending",
		AudioS3Status: "not_configured", APIKeyID: &apiKeyID,
	}
	if err := db.CreateAudioTranscriptionWithJob(ctx, local, path); err != nil {
		t.Fatal(err)
	}

	cleanupAfter := time.Now().UTC().Add(time.Hour)
	// Force failure at COMMIT, after all deletion statements have run.
	// A rollback must leave the accepted bytes available for a later retry.
	guard := "deletion_guard_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+guard+" (owner uuid REFERENCES users(id) DEFERRABLE INITIALLY DEFERRED)"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(ctx, "DROP TABLE "+guard); err != nil {
			t.Errorf("remove deferred deletion guard: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, "INSERT INTO "+guard+" VALUES ($1)", userID); err != nil {
		t.Fatal(err)
	}
	_, failed := db.RequestAccountDeletion(ctx, userID, &providerID, cleanupAfter)
	var pgErr *pgconn.PgError
	if !errors.As(failed, &pgErr) || pgErr.Code != "23503" || !strings.Contains(failed.Error(), "commit account deletion") {
		t.Fatalf("expected deferred foreign key failure at commit, got %v", failed)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "synthetic local upload" {
		t.Fatalf("rollback lost accepted local source: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM "+guard+" WHERE owner=$1", userID); err != nil {
		t.Fatal(err)
	}
	request, err := db.RequestAccountDeletion(ctx, userID, &providerID, cleanupAfter)
	if err != nil {
		t.Fatalf("RequestAccountDeletion() error = %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, request.ID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM account_deletion_requests WHERE id = $1`, request.ID)
	})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("local recording survived account deletion: %v", err)
	}
	var waveformJobs int
	if err := db.Get(&waveformJobs, `SELECT count(*) FROM background_jobs WHERE resource_id=$1 AND job_type='audio_waveform'`, audioID); err != nil || waveformJobs != 0 {
		t.Fatalf("waveform jobs survived account purge: %d %v", waveformJobs, err)
	}

	loadedRequest, err := db.GetAccountDeletionRequest(ctx, request.ID)
	if err != nil {
		t.Fatalf("GetAccountDeletionRequest() error = %v", err)
	}
	if loadedRequest.ProviderUserID == nil || *loadedRequest.ProviderUserID != providerID {
		t.Fatalf("loaded retired provider user ID = %#v", loadedRequest.ProviderUserID)
	}

	for table, id := range map[string]string{
		"users":                userID,
		"api_keys":             apiKeyID,
		"transcripts":          transcriptID,
		"audio_transcriptions": audioID,
		"pdf_extractions":      pdfID,
		"ai_content_reports":   reportID,
	} {
		var count int
		query := "SELECT COUNT(*) FROM " + table + " WHERE id = $1"
		if err := db.GetContext(ctx, &count, query, id); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s row remained after deletion", table)
		}
	}

	var keys []string
	if err := json.Unmarshal(request.ObjectKeys, &keys); err != nil {
		t.Fatalf("decode object keys: %v", err)
	}
	expectedKeys := []string{ownedObjectKey, pendingObjectKey}
	sort.Strings(expectedKeys)
	if len(keys) != 2 || keys[0] != expectedKeys[0] || keys[1] != expectedKeys[1] {
		t.Fatalf("object keys = %#v", keys)
	}

	blocked, err := db.HasAccountDeletionTombstone(ctx, providerID)
	if err != nil || !blocked {
		t.Fatalf("deletion tombstone = %v, %v", blocked, err)
	}
	var jobStatus string
	if err := db.GetContext(ctx, &jobStatus, `
		SELECT status FROM background_jobs
		WHERE job_type = 'account_deletion' AND resource_id = $1`, request.ID); err != nil {
		t.Fatalf("load deletion job: %v", err)
	}
	if jobStatus != "queued" {
		t.Fatalf("deletion job status = %q", jobStatus)
	}
	var deletionJobID string
	if err := db.GetContext(ctx, &deletionJobID, `
		UPDATE background_jobs
		SET status = 'running', attempts = max_attempts, locked_by = 'test-worker',
			locked_at = NOW(), lease_expires_at = NOW() + INTERVAL '1 minute'
		WHERE job_type = 'account_deletion' AND resource_id = $1
		RETURNING id`, request.ID); err != nil {
		t.Fatalf("exhaust deletion job attempts: %v", err)
	}
	if err := db.RequeueBackgroundJob(
		ctx, deletionJobID, "test-worker", "provider unavailable", time.Minute, true,
	); err != nil {
		t.Fatalf("durably requeue deletion job: %v", err)
	}
	var retried struct {
		Status   string `db:"status"`
		Attempts int    `db:"attempts"`
	}
	if err := db.GetContext(ctx, &retried, `
		SELECT status, attempts FROM background_jobs WHERE id = $1`, deletionJobID); err != nil {
		t.Fatalf("load requeued deletion job: %v", err)
	}
	if retried.Status != "queued" || retried.Attempts != 0 {
		t.Fatalf("requeued deletion job = %#v, want queued with reset attempts", retried)
	}
	if err := db.MarkAccountIdentityDeleted(ctx, request.ID); err != nil {
		t.Fatalf("MarkAccountIdentityDeleted() error = %v", err)
	}
	if err := db.CompleteAccountDeletion(ctx, request.ID); err != nil {
		t.Fatalf("CompleteAccountDeletion() error = %v", err)
	}
	completed, err := db.GetAccountDeletionRequest(ctx, request.ID)
	if err != nil {
		t.Fatalf("reload completed deletion: %v", err)
	}
	if completed.Status != "completed" || completed.ProviderUserID != nil || string(completed.ObjectKeys) != "[]" {
		t.Fatalf("completed deletion retained provider data: %#v", completed)
	}
}

func TestRequestNativeAccountDeletionPurgesOwnedDataAndPreservesOtherUsers(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	ownedObjectKey := "audio/" + uuid.NewString() + ".m4a"

	var userID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash, name)
		VALUES ($1, '', 'Native Deletion') RETURNING id`, uuid.NewString()+"@example.com").Scan(&userID); err != nil {
		t.Fatalf("insert native user: %v", err)
	}
	var otherUserID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash, name)
		VALUES ($1, '', 'Other User') RETURNING id`, uuid.NewString()+"@example.com").Scan(&otherUserID); err != nil {
		t.Fatalf("insert other user: %v", err)
	}
	t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, otherUserID) })

	var audioID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions (
			filename, original_name, status, audio_s3_key, user_id
		) VALUES ('native.m4a', 'native.m4a', 'completed', $1, $2)
		RETURNING id`, ownedObjectKey, userID).Scan(&audioID); err != nil {
		t.Fatalf("insert native audio: %v", err)
	}
	var otherAudioID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions (
			filename, original_name, status, audio_s3_key, user_id
		) VALUES ('other.m4a', 'other.m4a', 'completed', $1, $2)
		RETURNING id`, "audio/"+uuid.NewString()+".m4a", otherUserID).Scan(&otherAudioID); err != nil {
		t.Fatalf("insert other audio: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, otherAudioID)
	})

	receiptToken := "mta_del_" + strings.Repeat("a", 43)
	request, err := db.RequestAccountDeletionWithReceipt(ctx, userID, nil, time.Now().UTC(), receiptToken)
	if err != nil {
		t.Fatalf("RequestAccountDeletion(native) error = %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, request.ID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM account_deletion_requests WHERE id = $1`, request.ID)
	})
	if request.ProviderUserID != nil || request.ProviderUserHash != "" || request.ProviderDeletedAt == nil {
		t.Fatalf("native deletion retained provider state: %#v", request)
	}
	if request.DeletionReceiptHash == "" || request.DeletionReceiptHash == receiptToken {
		t.Fatalf("deletion receipt was not stored as a one-way hash: %#v", request)
	}
	confirmed, err := db.HasAccountDeletionReceipt(ctx, receiptToken)
	if err != nil || !confirmed {
		t.Fatalf("committed deletion receipt = %v, %v", confirmed, err)
	}
	unknown, err := db.HasAccountDeletionReceipt(ctx, "mta_del_"+strings.Repeat("b", 43))
	if err != nil || unknown {
		t.Fatalf("unknown deletion receipt = %v, %v", unknown, err)
	}

	for table, id := range map[string]string{
		"users":                userID,
		"audio_transcriptions": audioID,
	} {
		var count int
		if err := db.GetContext(ctx, &count, "SELECT COUNT(*) FROM "+table+" WHERE id = $1", id); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s row remained after native deletion", table)
		}
	}
	var otherCount int
	if err := db.GetContext(ctx, &otherCount, `SELECT COUNT(*) FROM users WHERE id = $1`, otherUserID); err != nil || otherCount != 1 {
		t.Fatalf("other user count = %d, %v", otherCount, err)
	}
	if err := db.GetContext(ctx, &otherCount, `SELECT COUNT(*) FROM audio_transcriptions WHERE id = $1`, otherAudioID); err != nil || otherCount != 1 {
		t.Fatalf("other audio count = %d, %v", otherCount, err)
	}
	var keys []string
	if err := json.Unmarshal(request.ObjectKeys, &keys); err != nil {
		t.Fatalf("decode native object keys: %v", err)
	}
	if len(keys) != 1 || keys[0] != ownedObjectKey {
		t.Fatalf("native object keys = %#v", keys)
	}
}
