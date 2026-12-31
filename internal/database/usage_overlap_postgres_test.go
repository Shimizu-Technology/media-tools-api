package database

import (
	"context"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/google/uuid"
)

// runOverlappingRefusals commits attempt A, pauses A before its final cutoff
// check, runs betweenAAndB (e.g., Stop+Retry or lease reclaim) to produce
// attempt B's context, commits B, and then refuses A and B in the requested
// order ("a-then-b" or "b-then-a").
func runOverlappingRefusals(
	t *testing.T,
	ctxA context.Context,
	reserveA func(context.Context) error,
	between func() (context.Context, func(context.Context) error),
	order string,
	op modelpolicy.Operation,
) {
	t.Helper()
	bCommitted := make(chan struct{})
	releaseB := make(chan struct{})
	bDone := make(chan error, 1)

	aRefused := false
	attemptA := modelpolicy.WithReservation(ctxA, func(c context.Context) error {
		if err := reserveA(c); err != nil {
			return err
		}
		ctxB, reserveB := between()
		go func() {
			bRefused := false
			attemptB := modelpolicy.WithReservation(ctxB, func(cb context.Context) error {
				if err := reserveB(cb); err != nil {
					return err
				}
				close(bCommitted)
				<-releaseB
				bRefused = true
				return nil
			})
			bDone <- modelpolicy.ReserveForDispatch(attemptB, func() error {
				if bRefused {
					return &modelpolicy.Unavailable{Operation: op}
				}
				return nil
			})
		}()
		<-bCommitted
		if order == "b-then-a" {
			close(releaseB)
			if err := <-bDone; !modelpolicy.Refused(err) {
				t.Errorf("attempt B expected refusal, got %v", err)
			}
		}
		aRefused = true
		return nil
	})

	errA := modelpolicy.ReserveForDispatch(attemptA, func() error {
		if aRefused {
			return &modelpolicy.Unavailable{Operation: op}
		}
		return nil
	})
	if !modelpolicy.Refused(errA) {
		t.Fatalf("attempt A expected refusal, got %v", errA)
	}
	if order == "a-then-b" {
		close(releaseB)
		if err := <-bDone; !modelpolicy.Refused(err) {
			t.Fatalf("attempt B expected refusal, got %v", err)
		}
	}
}

func TestOverlappingTranscriptionDurationRefusal(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()

	setupAudio := func(t *testing.T) (owner, audioID string, lease JobLease) {
		t.Helper()
		owner = createPasswordTestUser(t, db)
		if err := db.EnsureUsagePolicy(ctx, owner, 300, 10, "", ""); err != nil {
			t.Fatal(err)
		}
		audioID = insertTestAudio(t, db, "pending")
		if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2 WHERE id=$1`, audioID, owner); err != nil {
			t.Fatal(err)
		}
		lease = JobLease{Owner: "worker/a"}
		if err := db.QueryRowContext(ctx, `UPDATE background_jobs
			SET status='running', locked_by=$2, lease_expires_at=NOW()+interval '1 minute'
			WHERE resource_id=$1 AND job_type='audio_transcription'
			RETURNING id, lease_token`, audioID, lease.Owner).Scan(&lease.JobID, &lease.Token); err != nil {
			t.Fatal(err)
		}
		return owner, audioID, lease
	}

	stopAndRetry := func(t *testing.T, owner, audioID string) JobLease {
		t.Helper()
		at, err := db.CancelAudioTranscriptionForActor(ctx, audioID, &owner, nil, "Stopped")
		if err != nil {
			t.Fatal(err)
		}
		at.Status = "pending"
		_, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, at, &owner, nil)
		if err != nil || !prepared {
			t.Fatalf("prepare retry: prepared=%v err=%v", prepared, err)
		}
		next := JobLease{Owner: "worker/b"}
		if err := db.QueryRowContext(ctx, `UPDATE background_jobs
			SET status='running', locked_by=$2, lease_expires_at=NOW()+interval '1 minute'
			WHERE resource_id=$1 AND status='queued' AND job_type='audio_transcription'
			RETURNING id, lease_token`, audioID, next.Owner).Scan(&next.JobID, &next.Token); err != nil {
			t.Fatal(err)
		}
		return next
	}

	reclaimJob := func(t *testing.T, lease JobLease) JobLease {
		t.Helper()
		if err := db.ExpireBackgroundJobLease(ctx, lease.JobID, lease.Owner); err != nil {
			t.Fatal(err)
		}
		next := JobLease{JobID: lease.JobID, Owner: "worker/b"}
		if err := db.QueryRowContext(ctx, `UPDATE background_jobs
			SET locked_by=$2, attempts=attempts+1, lease_expires_at=NOW()+interval '1 minute'
			WHERE id=$1 RETURNING lease_token`, lease.JobID, next.Owner).Scan(&next.Token); err != nil {
			t.Fatal(err)
		}
		return next
	}

	for _, mode := range []string{"stop-retry", "reclaim"} {
		for _, order := range []string{"a-then-b", "b-then-a"} {
			t.Run(mode+"/both-refuse/"+order, func(t *testing.T) {
				owner, audioID, leaseA := setupAudio(t)
				reserve := func(c context.Context) error {
					return db.ReserveTranscriptionDuration(c, &owner, nil, audioID, 45)
				}
				runOverlappingRefusals(t, WithUsageClaimLease(ctx, leaseA), reserve, func() (context.Context, func(context.Context) error) {
					var leaseB JobLease
					if mode == "stop-retry" {
						leaseB = stopAndRetry(t, owner, audioID)
					} else {
						leaseB = reclaimJob(t, leaseA)
					}
					return WithUsageClaimLease(ctx, leaseB), reserve
				}, order, modelpolicy.Speech)

				u, err := db.AccountUsage(ctx, owner)
				if err != nil {
					t.Fatal(err)
				}
				if u.TranscriptionSeconds != 0 {
					t.Fatalf("expected 0 transcription seconds when both attempts refused, got %d", u.TranscriptionSeconds)
				}
			})
		}
	}

	t.Run("stop-retry/b-dispatches-a-refuses", func(t *testing.T) {
		owner, audioID, leaseA := setupAudio(t)
		reserve := func(c context.Context) error {
			return db.ReserveTranscriptionDuration(c, &owner, nil, audioID, 45)
		}
		refuseAfterCommit(t, WithUsageClaimLease(ctx, leaseA), reserve, func() error {
			leaseB := stopAndRetry(t, owner, audioID)
			attemptB := modelpolicy.WithReservation(WithUsageClaimLease(ctx, leaseB), reserve)
			return modelpolicy.ReserveForDispatch(attemptB, func() error { return nil })
		})
		u, err := db.AccountUsage(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		if u.TranscriptionSeconds != 45 {
			t.Fatalf("expected dispatched replacement charge 45s to remain, got %d", u.TranscriptionSeconds)
		}
	})

	t.Run("stop-retry/a-dispatches-b-refuses", func(t *testing.T) {
		owner, audioID, leaseA := setupAudio(t)
		reserve := func(c context.Context) error {
			return db.ReserveTranscriptionDuration(c, &owner, nil, audioID, 45)
		}
		attemptA := modelpolicy.WithReservation(WithUsageClaimLease(ctx, leaseA), reserve)
		if err := modelpolicy.ReserveForDispatch(attemptA, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		leaseB := stopAndRetry(t, owner, audioID)
		refuseAfterCommit(t, WithUsageClaimLease(ctx, leaseB), reserve, func() error { return nil })
		u, err := db.AccountUsage(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		if u.TranscriptionSeconds != 45 {
			t.Fatalf("expected prior dispatched charge 45s to remain, got %d", u.TranscriptionSeconds)
		}
	})

	t.Run("prior-dispatch-unknown/b-refuses", func(t *testing.T) {
		owner, audioID, leaseA := setupAudio(t)
		// Simulate a legacy/pre-existing paid row where dispatch_settled defaults to TRUE.
		if _, err := db.ExecContext(ctx, `
			INSERT INTO account_monthly_usage(user_id, month, transcription_seconds)
			VALUES($1, date_trunc('month', NOW() AT TIME ZONE 'UTC')::date, 45)
			ON CONFLICT(user_id, month) DO UPDATE SET transcription_seconds=45;
			INSERT INTO account_transcription_usage(user_id, resource_id, month, seconds, provisional)
			VALUES($1, $2, date_trunc('month', NOW() AT TIME ZONE 'UTC')::date, 45, FALSE)
			ON CONFLICT(user_id, resource_id, month) DO UPDATE SET seconds=45, provisional=FALSE, dispatch_settled=TRUE, pending_attempt_tokens='{}';
		`, owner, audioID); err != nil {
			t.Fatal(err)
		}
		refuseAfterCommit(t, WithUsageClaimLease(ctx, leaseA), func(c context.Context) error {
			return db.ReserveTranscriptionDuration(c, &owner, nil, audioID, 45)
		}, func() error { return nil })
		u, err := db.AccountUsage(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		if u.TranscriptionSeconds != 45 {
			t.Fatalf("unknown prior dispatch must be preserved conservatively, got %d", u.TranscriptionSeconds)
		}
	})

	t.Run("month-boundary/preserves-prior-month-releases-current", func(t *testing.T) {
		owner, audioID, leaseA := setupAudio(t)
		const prevMonth = "(date_trunc('month', NOW() AT TIME ZONE 'UTC') - INTERVAL '1 month')::date"
		if _, err := db.ExecContext(ctx, `
			INSERT INTO account_monthly_usage(user_id, month, transcription_seconds) VALUES($1, `+prevMonth+`, 45);
			INSERT INTO account_transcription_usage(user_id, resource_id, month, seconds, provisional)
			VALUES($1, $2, `+prevMonth+`, 45, FALSE);
		`, owner, audioID); err != nil {
			t.Fatal(err)
		}
		refuseAfterCommit(t, WithUsageClaimLease(ctx, leaseA), func(c context.Context) error {
			return db.ReserveTranscriptionDuration(c, &owner, nil, audioID, 45)
		}, func() error { return nil })
		var prevSeconds int64
		if err := db.GetContext(ctx, &prevSeconds, `SELECT transcription_seconds FROM account_monthly_usage WHERE user_id=$1 AND month=`+prevMonth, owner); err != nil {
			t.Fatal(err)
		}
		if prevSeconds != 45 {
			t.Fatalf("prior month charge altered: got %d, want 45", prevSeconds)
		}
		u, err := db.AccountUsage(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		if u.TranscriptionSeconds != 0 {
			t.Fatalf("current month refusal leaked: got %d, want 0", u.TranscriptionSeconds)
		}
	})
}

func TestOverlappingAutomaticAIUsageRefusal(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()

	setupJob := func(t *testing.T) (owner, jobID string, lease JobLease) {
		t.Helper()
		owner = createPasswordTestUser(t, db)
		if err := db.EnsureUsagePolicy(ctx, owner, 300, 10, "", ""); err != nil {
			t.Fatal(err)
		}
		audioID := insertTestAudio(t, db, "completed")
		lease = JobLease{Owner: "worker/a"}
		if err := db.QueryRowContext(ctx, `INSERT INTO background_jobs(job_type, resource_id, status, attempts, locked_by, lease_expires_at)
			VALUES('audio_summary', $1, 'running', 1, $2, NOW()+interval '1 minute')
			RETURNING id, lease_token`, audioID, lease.Owner).Scan(&lease.JobID, &lease.Token); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE id=$1`, lease.JobID)
		})
		return owner, lease.JobID, lease
	}

	reclaim := func(t *testing.T, lease JobLease) JobLease {
		t.Helper()
		if err := db.ExpireBackgroundJobLease(ctx, lease.JobID, lease.Owner); err != nil {
			t.Fatal(err)
		}
		next := JobLease{JobID: lease.JobID, Owner: "worker/b"}
		if err := db.QueryRowContext(ctx, `UPDATE background_jobs
			SET locked_by=$2, attempts=attempts+1, lease_expires_at=NOW()+interval '1 minute'
			WHERE id=$1 RETURNING lease_token`, lease.JobID, next.Owner).Scan(&next.Token); err != nil {
			t.Fatal(err)
		}
		return next
	}

	for _, order := range []string{"a-then-b", "b-then-a"} {
		t.Run("reclaim/both-refuse/"+order, func(t *testing.T) {
			owner, jobID, leaseA := setupJob(t)
			reserve := func(c context.Context) error {
				return db.ReserveAutomaticAIRequest(c, &owner, nil, jobID+":summary")
			}
			runOverlappingRefusals(t, WithUsageClaimLease(ctx, leaseA), reserve, func() (context.Context, func(context.Context) error) {
				leaseB := reclaim(t, leaseA)
				return WithUsageClaimLease(ctx, leaseB), reserve
			}, order, modelpolicy.Text)

			u, err := db.AccountUsage(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if u.AIRequests != 0 {
				t.Fatalf("expected 0 AI requests when both attempts refused, got %d", u.AIRequests)
			}
		})
	}

	t.Run("reclaim/b-dispatches-a-refuses", func(t *testing.T) {
		owner, jobID, leaseA := setupJob(t)
		reserve := func(c context.Context) error {
			return db.ReserveAutomaticAIRequest(c, &owner, nil, jobID+":summary")
		}
		refuseAfterCommit(t, WithUsageClaimLease(ctx, leaseA), reserve, func() error {
			leaseB := reclaim(t, leaseA)
			attemptB := modelpolicy.WithReservation(WithUsageClaimLease(ctx, leaseB), reserve)
			return modelpolicy.ReserveForDispatch(attemptB, func() error { return nil })
		})
		u, err := db.AccountUsage(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		if u.AIRequests != 1 {
			t.Fatalf("expected dispatched replacement charge 1 to remain, got %d", u.AIRequests)
		}
	})

	t.Run("reclaim/a-dispatches-b-refuses", func(t *testing.T) {
		owner, jobID, leaseA := setupJob(t)
		reserve := func(c context.Context) error {
			return db.ReserveAutomaticAIRequest(c, &owner, nil, jobID+":summary")
		}
		attemptA := modelpolicy.WithReservation(WithUsageClaimLease(ctx, leaseA), reserve)
		if err := modelpolicy.ReserveForDispatch(attemptA, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		leaseB := reclaim(t, leaseA)
		refuseAfterCommit(t, WithUsageClaimLease(ctx, leaseB), reserve, func() error { return nil })
		u, err := db.AccountUsage(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		if u.AIRequests != 1 {
			t.Fatalf("expected prior dispatched charge 1 to remain, got %d", u.AIRequests)
		}
	})

	t.Run("prior-dispatch-unknown/b-refuses", func(t *testing.T) {
		owner, jobID, leaseA := setupJob(t)
		if _, err := db.ExecContext(ctx, `
			INSERT INTO account_monthly_usage(user_id, month, ai_requests)
			VALUES($1, date_trunc('month', NOW() AT TIME ZONE 'UTC')::date, 1);
			INSERT INTO account_ai_request_reservations(user_id, reservation_key, month)
			VALUES($1, $2, date_trunc('month', NOW() AT TIME ZONE 'UTC')::date);
		`, owner, jobID+":summary"); err != nil {
			t.Fatal(err)
		}
		refuseAfterCommit(t, WithUsageClaimLease(ctx, leaseA), func(c context.Context) error {
			return db.ReserveAutomaticAIRequest(c, &owner, nil, jobID+":summary")
		}, func() error { return nil })
		u, err := db.AccountUsage(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		if u.AIRequests != 1 {
			t.Fatalf("unknown prior dispatch must be preserved conservatively, got %d", u.AIRequests)
		}
	})
}

func TestOverlappingManualSummarySlotRefusal(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()

	setupManualSummary := func(t *testing.T, kind string) (owner string, lease JobLease) {
		t.Helper()
		owner = createPasswordTestUser(t, db)
		if err := db.EnsureUsagePolicy(ctx, owner, 300, 10, "", ""); err != nil {
			t.Fatal(err)
		}
		var resource string
		if kind == "audio_summary" {
			resource = insertTestAudio(t, db, "completed")
			if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2 WHERE id=$1`, resource, owner); err != nil {
				t.Fatal(err)
			}
			at, err := db.GetAudioTranscription(ctx, resource)
			if err != nil {
				t.Fatal(err)
			}
			at.SummaryStatus = "pending"
			if err := db.QueueAudioSummary(ctx, at, []byte(`{"length":"medium"}`), owner); err != nil {
				t.Fatal(err)
			}
		} else {
			video := &models.Transcript{YouTubeID: uuid.NewString()[:11], UserID: &owner, Status: models.StatusCompleted, TranscriptText: "Synthetic text"}
			if err := db.CreateTranscript(ctx, video); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = db.ExecContext(ctx, `DELETE FROM transcripts WHERE id=$1`, video.ID)
			})
			record := &models.Summary{ID: uuid.NewString(), TranscriptID: video.ID, Status: models.StatusPending, KeyPoints: []byte("[]"), Length: "medium", Style: "bullet"}
			if err := db.CreateSummary(ctx, record, []byte(`{"length":"medium"}`), owner); err != nil {
				t.Fatal(err)
			}
			resource = record.ID
		}
		t.Cleanup(func() {
			_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id=$1`, resource)
		})
		lease = JobLease{Owner: "worker/a"}
		if err := db.QueryRowContext(ctx, `UPDATE background_jobs
			SET status='running', locked_by=$2, lease_expires_at=NOW()+interval '1 minute'
			WHERE resource_id=$1 AND job_type=$3 AND payload ? 'pending_usage'
			RETURNING id, lease_token`, resource, lease.Owner, kind).Scan(&lease.JobID, &lease.Token); err != nil {
			t.Fatal(err)
		}
		return owner, lease
	}

	reclaim := func(t *testing.T, lease JobLease) JobLease {
		t.Helper()
		if err := db.ExpireBackgroundJobLease(ctx, lease.JobID, lease.Owner); err != nil {
			t.Fatal(err)
		}
		next := JobLease{JobID: lease.JobID, Owner: "worker/b"}
		if err := db.QueryRowContext(ctx, `UPDATE background_jobs
			SET locked_by=$2, attempts=attempts+1, lease_expires_at=NOW()+interval '1 minute'
			WHERE id=$1 RETURNING lease_token`, lease.JobID, next.Owner).Scan(&next.Token); err != nil {
			t.Fatal(err)
		}
		return next
	}

	for _, kind := range []string{"audio_summary", "summary_generation"} {
		t.Run(kind+"/b-fails-pre-dispatch-then-a-refuses", func(t *testing.T) {
			owner, leaseA := setupManualSummary(t, kind)
			refuseAfterCommit(t, ctx, func(c context.Context) error {
				return db.ConsumeSummarySlotWithLease(c, leaseA)
			}, func() error {
				leaseB := reclaim(t, leaseA)
				_, err := db.FailBackgroundJobWithLease(ctx, leaseB, "pre-dispatch failure")
				return err
			})
			u, err := db.AccountUsage(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if u.AIRequests != 0 {
				t.Fatalf("expected 0 AI requests after B failed pre-dispatch and A refused, got %d", u.AIRequests)
			}
		})

		t.Run(kind+"/a-refuses-then-b-fails-pre-dispatch", func(t *testing.T) {
			owner, leaseA := setupManualSummary(t, kind)
			var leaseB JobLease
			refuseAfterCommit(t, ctx, func(c context.Context) error {
				return db.ConsumeSummarySlotWithLease(c, leaseA)
			}, func() error {
				leaseB = reclaim(t, leaseA)
				return nil
			})
			if _, err := db.FailBackgroundJobWithLease(ctx, leaseB, "pre-dispatch failure"); err != nil {
				t.Fatal(err)
			}
			u, err := db.AccountUsage(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if u.AIRequests != 0 {
				t.Fatalf("expected 0 AI requests after A refused and B failed pre-dispatch, got %d", u.AIRequests)
			}
		})

		for _, order := range []string{"a-then-b", "b-then-a"} {
			t.Run(kind+"/both-consume-and-refuse/"+order, func(t *testing.T) {
				owner, leaseA := setupManualSummary(t, kind)
				var leaseB JobLease
				runOverlappingRefusals(t, ctx, func(c context.Context) error {
					return db.ConsumeSummarySlotWithLease(c, leaseA)
				}, func() (context.Context, func(context.Context) error) {
					leaseB = reclaim(t, leaseA)
					return ctx, func(cb context.Context) error {
						return db.ConsumeSummarySlotWithLease(cb, leaseB)
					}
				}, order, modelpolicy.Text)
				if _, err := db.FailBackgroundJobWithLease(ctx, leaseB, "refused"); err != nil {
					t.Fatal(err)
				}
				u, err := db.AccountUsage(ctx, owner)
				if err != nil {
					t.Fatal(err)
				}
				if u.AIRequests != 0 {
					t.Fatalf("expected 0 AI requests when both attempts refused, got %d", u.AIRequests)
				}
			})
		}

		t.Run(kind+"/both-consume-and-refuse/b-fails-then-a-refuses", func(t *testing.T) {
			owner, leaseA := setupManualSummary(t, kind)
			refuseAfterCommit(t, ctx, func(c context.Context) error {
				return db.ConsumeSummarySlotWithLease(c, leaseA)
			}, func() error {
				leaseB := reclaim(t, leaseA)
				refuseAfterCommit(t, ctx, func(cb context.Context) error {
					return db.ConsumeSummarySlotWithLease(cb, leaseB)
				}, func() error { return nil })
				_, err := db.FailBackgroundJobWithLease(ctx, leaseB, "refused")
				return err
			})
			u, err := db.AccountUsage(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if u.AIRequests != 0 {
				t.Fatalf("expected 0 AI requests after B refused+failed and A refused, got %d", u.AIRequests)
			}
		})

		t.Run(kind+"/b-consumes-and-dispatches-a-refuses", func(t *testing.T) {
			owner, leaseA := setupManualSummary(t, kind)
			var leaseB JobLease
			refuseAfterCommit(t, ctx, func(c context.Context) error {
				return db.ConsumeSummarySlotWithLease(c, leaseA)
			}, func() error {
				leaseB = reclaim(t, leaseA)
				attemptB := modelpolicy.WithReservation(ctx, func(cb context.Context) error {
					return db.ConsumeSummarySlotWithLease(cb, leaseB)
				})
				return modelpolicy.ReserveForDispatch(attemptB, func() error { return nil })
			})
			// Even if B later fails after reaching the provider, the slot stays charged.
			if _, err := db.FailBackgroundJobWithLease(ctx, leaseB, "provider error after dispatch"); err != nil {
				t.Fatal(err)
			}
			u, err := db.AccountUsage(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if u.AIRequests != 1 {
				t.Fatalf("expected dispatched replacement charge 1 to remain, got %d", u.AIRequests)
			}
		})

		t.Run(kind+"/a-dispatches-b-fails-pre-dispatch", func(t *testing.T) {
			owner, leaseA := setupManualSummary(t, kind)
			attemptA := modelpolicy.WithReservation(ctx, func(c context.Context) error {
				return db.ConsumeSummarySlotWithLease(c, leaseA)
			})
			if err := modelpolicy.ReserveForDispatch(attemptA, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			leaseB := reclaim(t, leaseA)
			if _, err := db.FailBackgroundJobWithLease(ctx, leaseB, "pre-dispatch failure"); err != nil {
				t.Fatal(err)
			}
			u, err := db.AccountUsage(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if u.AIRequests != 1 {
				t.Fatalf("expected prior dispatched charge 1 to remain, got %d", u.AIRequests)
			}
		})

		t.Run(kind+"/a-dispatches-b-consumes-and-refuses", func(t *testing.T) {
			owner, leaseA := setupManualSummary(t, kind)
			attemptA := modelpolicy.WithReservation(ctx, func(c context.Context) error {
				return db.ConsumeSummarySlotWithLease(c, leaseA)
			})
			if err := modelpolicy.ReserveForDispatch(attemptA, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			leaseB := reclaim(t, leaseA)
			refuseAfterCommit(t, ctx, func(c context.Context) error {
				return db.ConsumeSummarySlotWithLease(c, leaseB)
			}, func() error { return nil })
			if _, err := db.FailBackgroundJobWithLease(ctx, leaseB, "refused"); err != nil {
				t.Fatal(err)
			}
			u, err := db.AccountUsage(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if u.AIRequests != 1 {
				t.Fatalf("expected prior dispatched charge 1 to remain, got %d", u.AIRequests)
			}
		})

		t.Run(kind+"/prior-dispatch-unknown-b-fails", func(t *testing.T) {
			owner, leaseA := setupManualSummary(t, kind)
			// Simulate a legacy worker that stripped pending_usage without usage_dispatch.
			if _, err := db.ExecContext(ctx, `UPDATE background_jobs SET payload=payload-'pending_usage' WHERE id=$1`, leaseA.JobID); err != nil {
				t.Fatal(err)
			}
			leaseB := reclaim(t, leaseA)
			if _, err := db.FailBackgroundJobWithLease(ctx, leaseB, "pre-dispatch failure"); err != nil {
				t.Fatal(err)
			}
			u, err := db.AccountUsage(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if u.AIRequests != 1 {
				t.Fatalf("unknown prior dispatch must be preserved conservatively, got %d", u.AIRequests)
			}
		})

		t.Run(kind+"/month-boundary-refunds-admission-month", func(t *testing.T) {
			owner, leaseA := setupManualSummary(t, kind)
			const prevMonth = "(date_trunc('month', NOW() AT TIME ZONE 'UTC') - INTERVAL '1 month')::date"
			if _, err := db.ExecContext(ctx, `
				UPDATE account_monthly_usage SET month=`+prevMonth+` WHERE user_id=$1;
				UPDATE background_jobs
				SET payload=jsonb_set(payload, '{pending_usage,month}', to_jsonb(to_char(`+prevMonth+`, 'YYYY-MM-DD')))
				WHERE id=$2;
				INSERT INTO account_monthly_usage(user_id, month, ai_requests)
				VALUES($1, date_trunc('month', NOW() AT TIME ZONE 'UTC')::date, 1);
			`, owner, leaseA.JobID); err != nil {
				t.Fatal(err)
			}
			refuseAfterCommit(t, ctx, func(c context.Context) error {
				return db.ConsumeSummarySlotWithLease(c, leaseA)
			}, func() error {
				leaseB := reclaim(t, leaseA)
				_, err := db.FailBackgroundJobWithLease(ctx, leaseB, "pre-dispatch failure")
				return err
			})
			var prevRequests int64
			if err := db.GetContext(ctx, &prevRequests, `SELECT ai_requests FROM account_monthly_usage WHERE user_id=$1 AND month=`+prevMonth, owner); err != nil {
				t.Fatal(err)
			}
			if prevRequests != 0 {
				t.Fatalf("admission month not refunded: got %d, want 0", prevRequests)
			}
			u, err := db.AccountUsage(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if u.AIRequests != 1 {
				t.Fatalf("current month usage altered: got %d, want 1", u.AIRequests)
			}
		})
	}
}
