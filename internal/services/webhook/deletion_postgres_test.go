package webhook

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDeleteAfterFirstAttemptStopsWebhookRetries(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL required")
	}
	db, err := database.NewWithSimpleProtocol(url, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner, id := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, "INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')", owner, owner+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	wh := models.Webhook{URL: "https://192.0.2.1/fixture", UserID: &owner, Events: []string{"audio.failed"}, Active: true}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		for _, q := range []string{"DELETE FROM audio_transcriptions WHERE user_id=$1", "DELETE FROM webhooks WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			if _, err := db.ExecContext(cleanup, q, owner); err != nil {
				t.Error(err)
			}
		}
	}()
	if err := db.CreateWebhook(ctx, &wh); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO audio_transcriptions(id,filename,original_name,status,user_id) VALUES($1,'test.wav','test','failed',$2)", id, owner); err != nil {
		t.Fatal(err)
	}
	// A local transport is the only destination. Simulate deletion while
	// the first request is in flight, then ask the service to retry it.
	calls := 0
	svc := &Service{shutdownCh: make(chan struct{}), db: db, client: &http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 1 {
			t.Fatal("delivery retried after item deletion")
		}
		if err := db.DeleteAudioTranscriptionForActor(ctx, id, &owner, nil); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}}
	svc.deliverWithRetry(wh, "audio.failed", []byte(`{"data":{"id":"`+id+`"}}`))
	rows, err := db.ListWebhookDeliveries(ctx, wh.ID, 5)
	if err != nil || calls != 1 || len(rows) != 1 || rows[0].Attempts != 1 || rows[0].Status != "failed" || rows[0].LastError != errDeliveryRevoked.Error() {
		t.Fatalf("calls=%d deliveries=%+v err=%v", calls, rows, err)
	}
}
