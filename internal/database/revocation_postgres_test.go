package database

import (
	"context"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/google/uuid"
)

func TestDeleteReleasesUndispatchedSummaries(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	for _, kind := range []string{"audio", "transcript"} {
		for _, scope := range []string{"actor", "internal"} {
			for _, state := range []string{"queued", "claimed", "dispatched", "refused"} {
				t.Run(kind+"/"+scope+"/"+state, func(t *testing.T) {
					must := func(err error) {
						t.Helper()
						if err != nil {
							t.Fatal(err)
						}
					}
					owner := createPasswordTestUser(t, db)
					must(db.EnsureUsagePolicy(ctx, owner, 300, 10, "", ""))
					var resource string
					var remove func() error
					if kind == "audio" {
						resource = insertTestAudio(t, db, "completed")
						_, err := db.Exec("UPDATE audio_transcriptions SET user_id=$2 WHERE id=$1", resource, owner)
						must(err)
						at, err := db.GetAudioTranscription(ctx, resource)
						must(err)
						at.SummaryStatus = "pending"
						must(db.QueueAudioSummary(ctx, at, []byte(`{"length":"medium"}`), owner))
						remove = func() error {
							if scope == "actor" {
								return db.DeleteAudioTranscriptionForActor(ctx, resource, &owner, nil)
							}
							return db.DeleteAudioTranscription(ctx, resource)
						}
					} else {
						video := &models.Transcript{YouTubeID: uuid.NewString()[:11], UserID: &owner, Status: models.StatusCompleted, TranscriptText: "Synthetic text"}
						must(db.CreateTranscript(ctx, video))
						record := &models.Summary{ID: uuid.NewString(), TranscriptID: video.ID, Status: models.StatusPending, KeyPoints: []byte("[]"), Length: "medium", Style: "bullet"}
						must(db.CreateSummary(ctx, record, []byte(`{"length":"medium"}`), owner))
						resource = record.ID
						t.Cleanup(func() {
							_, err := db.Exec("DELETE FROM background_jobs WHERE resource_id=$1", resource)
							if err != nil {
								t.Error(err)
							}
						})
						remove = func() error {
							if scope == "actor" {
								return db.DeleteTranscriptForActor(ctx, video.ID, &owner, nil)
							}
							return db.DeleteTranscript(ctx, video.ID)
						}
					}
					before, err := db.AccountUsage(ctx, owner)
					must(err)
					if before.AIRequests != 1 {
						t.Fatalf("no reservation: %+v", before)
					}
					var lease JobLease
					lease.Owner = "fixture"
					if state != "queued" {
						must(db.QueryRowContext(ctx, `UPDATE background_jobs SET status='running',locked_by=$2,lease_expires_at=now()+interval '1 minute' WHERE resource_id=$1 AND payload ? 'pending_usage' RETURNING id,lease_token`, resource, lease.Owner).Scan(&lease.JobID, &lease.Token))
					}
					if state == "refused" {
						refuseAfterCommit(t, ctx, func(c context.Context) error { return db.ConsumeSummarySlotWithLease(c, lease) }, remove)
					} else {
						if state == "dispatched" {
							must(db.ConsumeSummarySlotWithLease(ctx, lease))
						}
						must(remove())
					}
					usage, err := db.AccountUsage(ctx, owner)
					must(err)
					var want int64
					if state == "dispatched" {
						want = 1
					}
					if usage.AIRequests != want {
						t.Fatalf("after delete: %d AI requests, want %d", usage.AIRequests, want)
					}
				})
			}
		}
	}
}

// Place a control action between the reservation commit and final cutoff check.
func refuseAfterCommit(t *testing.T, ctx context.Context, reserve func(context.Context) error, control func() error) {
	t.Helper()
	refused := false
	attempt := modelpolicy.WithReservation(ctx, func(c context.Context) error {
		if err := reserve(c); err != nil {
			return err
		}
		if err := control(); err != nil {
			return err
		}
		refused = true
		return nil
	})
	err := modelpolicy.ReserveForDispatch(attempt, func() error {
		if refused {
			return &modelpolicy.Unavailable{Operation: modelpolicy.Speech}
		}
		return nil
	})
	if !modelpolicy.Refused(err) {
		t.Fatalf("expected final cutoff refusal: %v", err)
	}
}

func TestRevokedClaimRefusal(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	for _, action := range []string{"delete", "stop", "stop-retry", "delete-automatic"} {
		t.Run(action, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			owner := createPasswordTestUser(t, db)
			must(db.EnsureUsagePolicy(ctx, owner, 300, 10, "", ""))
			id := insertTestAudio(t, db, "pending")
			_, err := db.Exec("UPDATE audio_transcriptions SET user_id=$2 WHERE id=$1", id, owner)
			must(err)
			lease := JobLease{Owner: "test"}
			must(db.QueryRowContext(ctx, `UPDATE background_jobs SET status='running',locked_by=$2,lease_expires_at=now()+interval '1 minute' WHERE resource_id=$1 AND job_type='audio_transcription' RETURNING id,lease_token`, id, lease.Owner).Scan(&lease.JobID, &lease.Token))
			reserve := func(c context.Context) error {
				if action == "delete-automatic" {
					return db.ReserveAutomaticAIRequest(c, &owner, nil, lease.JobID+":title")
				}
				return db.ReserveTranscriptionDuration(c, &owner, nil, id, 45)
			}
			refuseAfterCommit(t, WithUsageClaimLease(ctx, lease), reserve, func() error {
				if action == "delete" || action == "delete-automatic" {
					return db.DeleteAudioTranscriptionForActor(ctx, id, &owner, nil)
				}
				at, err := db.CancelAudioTranscriptionForActor(ctx, id, &owner, nil, "Stopped")
				if err != nil || action == "stop" {
					return err
				}
				at.Status = "pending"
				_, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, at, &owner, nil)
				must(err)
				if !prepared {
					t.Fatal("could not start retry")
				}
				next := JobLease{Owner: "replacement"}
				must(db.QueryRowContext(ctx, `UPDATE background_jobs SET status='running',locked_by=$2,lease_expires_at=now()+interval '1 minute' WHERE resource_id=$1 AND status='queued' AND job_type='audio_transcription' RETURNING id,lease_token`, id, next.Owner).Scan(&next.JobID, &next.Token))
				return reserve(WithUsageClaimLease(ctx, next))
			})
			u, err := db.AccountUsage(ctx, owner)
			must(err)
			var want int64
			if action == "stop-retry" {
				want = 45
			}
			if u.TranscriptionSeconds != want || u.AIRequests != 0 {
				t.Fatalf("got %d seconds and %d requests, want %d seconds and zero requests", u.TranscriptionSeconds, u.AIRequests, want)
			}
		})
	}
}

func TestLegacyFailedSourceNormalization(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	id := insertTestAudio(t, db, "processing")
	// Older releases left partial progress and a raw diagnostic on failure.
	if _, err := db.Exec(`UPDATE audio_transcriptions SET status='failed',processing_stage='starting',processing_progress=5,error_message='moov atom not found' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	at, err := db.GetAudioTranscription(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.NormalizeInvalidAudioSource(ctx, id, "different error"); err != nil {
		t.Fatal(err)
	}
	unchanged, err := db.GetAudioTranscription(ctx, id)
	if err != nil || unchanged.ProcessingProgress != 5 {
		t.Fatalf("stale normalization changed row: %v", err)
	}
	if err := db.NormalizeInvalidAudioSource(ctx, id, at.ErrorMessage); err != nil {
		t.Fatal(err)
	}
	normalized, err := db.GetAudioTranscription(ctx, id)
	if err != nil || normalized.ProcessingStage != "invalid_source" || normalized.ProcessingProgress != 100 || normalized.ErrorMessage != InvalidAudioSourcePublicMessage {
		t.Fatalf("normalization failed: %+v %v", normalized, err)
	}
	if _, err := db.Exec(`UPDATE audio_transcriptions SET processing_progress=60 WHERE id=$1`, id); err == nil {
		t.Fatal("late worker rewrote normalized progress")
	}
}
