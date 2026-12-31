package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func TestWebhookAdmissionWaitsForDeleteDecision(t *testing.T) {
	forEachPostgresProtocol(t, func(t *testing.T, db *DB) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		owner := createPasswordTestUser(t, db)
		wh := models.Webhook{UserID: &owner, URL: "https://example.invalid", Events: []string{"audio.failed"}, Active: true}
		if err := db.CreateWebhook(ctx, &wh); err != nil {
			t.Fatal(err)
		}
		cleanupLeaseFixture(t, db, "DELETE FROM webhooks WHERE id=$1", wh.ID)
		for _, commit := range []bool{false, true} {
			id := insertTestAudio(t, db, "failed")
			tx, err := db.BeginTxx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var pid int
			if err := tx.GetContext(ctx, &pid, "DELETE FROM audio_transcriptions WHERE id=$1 RETURNING pg_backend_pid()", id); err != nil {
				t.Fatal(err)
			}
			event := &models.WebhookDelivery{WebhookID: wh.ID, Event: "audio.failed", Status: "pending", Payload: `{"data":{"id":"` + id + `","error_message":"original failure"}}`}
			done := make(chan error, 1)
			go func() { done <- db.CreateWebhookDelivery(ctx, event) }()
			waitForFixtureLock(t, ctx, db, pid, done)
			if commit {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if err := <-done; !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("delivery after delete commit: %v", err)
				}
			} else {
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatalf("lost event after delete rollback: %v", err)
				}
				var message string
				if err := db.GetContext(ctx, &message, "SELECT payload #>> '{data,error_message}' FROM webhook_deliveries WHERE id=$1", event.ID); err != nil || message != "original failure" {
					t.Fatalf("committed payload: %q, %v", message, err)
				}
			}
		}
	})
}

func TestWebhookSourcesForAllSupportedEvents(t *testing.T) {
	forEachPostgresProtocol(t, func(t *testing.T, db *DB) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		owner := createPasswordTestUser(t, db)
		wh := models.Webhook{UserID: &owner, URL: "https://example.invalid", Active: true}
		for event := range models.ValidWebhookEvents {
			wh.Events = append(wh.Events, event)
		}
		if err := db.CreateWebhook(ctx, &wh); err != nil {
			t.Fatal(err)
		}
		cleanupLeaseFixture(t, db, "DELETE FROM webhooks WHERE id=$1", wh.ID)
		audioID, videoID, summaryID, pdfID, batchID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		for _, f := range []struct{ query, remove, id, owner string }{
			{"INSERT INTO audio_transcriptions(id,filename,original_name,status,user_id) VALUES($1,'test.wav','test','completed',$2)", "DELETE FROM audio_transcriptions WHERE id=$1", audioID, owner},
			{"INSERT INTO transcripts(id,youtube_id,youtube_url,status,user_id) VALUES($1,left(gen_random_uuid()::text,11),'https://example.invalid','completed',$2)", "DELETE FROM transcripts WHERE id=$1", videoID, owner},
			{"INSERT INTO summaries(id,model_used,status,transcript_id) VALUES($1,'test','completed',$2)", "DELETE FROM summaries WHERE id=$1", summaryID, videoID},
			{"INSERT INTO pdf_extractions(id,filename,original_name,user_id) VALUES($1,'test.pdf','test',$2)", "DELETE FROM pdf_extractions WHERE id=$1", pdfID, owner},
			{"INSERT INTO batches(id,status,total_count,user_id) VALUES($1,'completed',1,$2)", "DELETE FROM batches WHERE id=$1", batchID, owner},
		} {
			if _, err := db.ExecContext(ctx, f.query, f.id, f.owner); err != nil {
				t.Fatal(err)
			}
			cleanupLeaseFixture(t, db, f.remove, f.id)
		}
		sources := map[string]string{
			"audio.completed": audioID, "audio.failed": audioID,
			"transcript.completed": videoID, "transcript.failed": videoID,
			"summary.completed": summaryID, "summary.failed": summaryID,
			"pdf.completed": pdfID, "pdf.failed": pdfID, "batch.completed": batchID,
		}
		for event := range models.ValidWebhookEvents {
			field := "id"
			if event == "summary.failed" {
				field = "summary_id"
			}
			d := &models.WebhookDelivery{WebhookID: wh.ID, Event: event, Status: "pending", Payload: `{"data":{"` + field + `":"` + sources[event] + `"}}`}
			if err := db.CreateWebhookDelivery(ctx, d); err != nil {
				t.Fatalf("%s: %v", event, err)
			}
			if active, err := db.WebhookDeliveryActive(ctx, d); err != nil || !active {
				t.Fatalf("%s: active=%t, %v", event, active, err)
			}
			d.Payload = `{"data":{}}`
			if err := db.CreateWebhookDelivery(ctx, d); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("%s without a source: %v", event, err)
			}
		}
	})
}
