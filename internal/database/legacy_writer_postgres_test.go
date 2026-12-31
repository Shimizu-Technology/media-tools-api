package database

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// A pre-061 summary can have read the old text before either replacement
// or deletion. Replay its SQL directly so the new Go checks cannot help.
func TestLegacySegmentWriterCannotReplaceOrResurrectEvidence(t *testing.T) {
	forEachPostgresProtocol(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		for _, tc := range []struct{ kind, insert, remove string }{
			{"audio", "INSERT INTO audio_transcriptions(id,filename,original_name,transcript_text,status) VALUES($1,'fixture.wav','Synthetic','current','completed')", "DELETE FROM audio_transcriptions WHERE id=$1"},
			{"transcript", "INSERT INTO transcripts(id,youtube_id,youtube_url,transcript_text,status) VALUES($1,$2,'https://example.invalid','current','completed')", "DELETE FROM transcripts WHERE id=$1"},
			{"pdf", "INSERT INTO pdf_extractions(id,filename,original_name,text_content) VALUES($1,'fixture.pdf','Synthetic','current')", "DELETE FROM pdf_extractions WHERE id=$1"},
		} {
			t.Run(tc.kind, func(t *testing.T) {
				id := uuid.NewString()
				args := []any{id}
				if tc.kind == "transcript" {
					args = append(args, id[:11])
				}
				if _, err := db.ExecContext(ctx, tc.insert, args...); err != nil {
					t.Fatal(err)
				}
				cleanupLeaseFixture(t, db, tc.remove, id)
				if err := db.EnsureLegacyMediaSegments(ctx, tc.kind, strings.ToUpper(id), "current", []models.MediaSegment{{Text: "current"}}, nil); err != nil {
					t.Fatal(err)
				}
				_, err := db.ExecContext(ctx, "DELETE FROM media_segments WHERE item_type=$1 AND item_id=$2", tc.kind, id)
				if !errors.Is(failureWriteError(err), ErrJobLeaseLost) {
					t.Errorf("legacy delete should be fenced, got %v", err)
				}
				rows, err := db.ListMediaSegments(ctx, tc.kind, id)
				if err != nil || len(rows) != 1 || rows[0].Text != "current" {
					t.Errorf("lost current evidence: %+v, %v", rows, err)
				}
				if _, err := db.ExecContext(ctx, tc.remove, id); err != nil {
					t.Fatal(err)
				}
				_, err = db.ExecContext(ctx, "INSERT INTO media_segments(item_type,item_id,ordinal,text) VALUES($1,$2,0,'stale')", tc.kind, id)
				if !errors.Is(failureWriteError(err), ErrJobLeaseLost) {
					t.Errorf("legacy insert after deletion should be fenced, got %v", err)
				}
				rows, err = db.ListMediaSegments(ctx, tc.kind, id)
				if err != nil || len(rows) != 0 {
					t.Errorf("orphan evidence: %+v, %v", rows, err)
				}
			})
		}
	})
}

// Old workers unconditionally unlink shared local inputs when they exit.
// They must never reach that code on a fresh or expired local claim.
func TestLegacyLocalAudioClaimRejected(t *testing.T) {
	forEachPostgresProtocol(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		for _, state := range []string{"queued", "expired"} {
			t.Run(state, func(t *testing.T) {
				id := uuid.NewString()
				if _, err := db.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,payload,max_attempts)
                    VALUES('audio_transcription',$1,'{"temp_file_path":"/tmp/synthetic.wav"}',3)`, id); err != nil {
					t.Fatal(err)
				}
				cleanupLeaseFixture(t, db, "DELETE FROM background_jobs WHERE resource_id=$1", id)
				const claim = `UPDATE background_jobs SET status='running',locked_by='pool',attempts=attempts+1,locked_at=NOW(),lease_expires_at=NOW()+INTERVAL '1 minute'`
				if state == "expired" {
					if _, err := db.ExecContext(ctx, `UPDATE background_jobs SET status='running',locked_by='pool',attempts=1,lease_token=gen_random_uuid(),lease_expires_at=NOW()-INTERVAL '1 minute' WHERE resource_id=$1`, id); err != nil {
						t.Fatal(err)
					}
				}
				_, err := db.ExecContext(ctx, claim+" WHERE resource_id=$1", id)
				if !errors.Is(failureWriteError(err), ErrJobLeaseLost) {
					t.Errorf("legacy claim should be fenced, got %v", err)
				}
				if _, err := db.ExecContext(ctx, claim+",lease_token=gen_random_uuid() WHERE resource_id=$1", id); err != nil {
					t.Fatalf("upgraded claim: %v", err)
				}
			})
		}
	})
}

func TestLegacyLocalAudioClaimBlocksMigration(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	migrate := func(direction string) error {
		body, err := os.ReadFile(filepath.Join("..", "..", "migrations", "061_fence_processing_attempts."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.ExecContext(ctx, string(body))
		return err
	}
	if err := migrate("down"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,payload,status,locked_by,lease_expires_at)
        VALUES('audio_transcription',gen_random_uuid(),'{"temp_file_path":"/tmp/synthetic.wav"}','running','old',NOW()-INTERVAL '1 minute')`); err != nil {
		t.Fatal(err)
	}
	if err := checkLocalAudioDrain(ctx, tx); err == nil || !strings.Contains(err.Error(), "drain local audio workers") {
		t.Fatalf("preflight failed to stop the upgrade before marking the schema dirty: %v", err)
	}
	if err := migrate("up"); err == nil || !strings.Contains(err.Error(), "drain local audio workers") {
		t.Fatalf("migration accepted an undrained legacy worker or returned the wrong error: %v", err)
	}
}
