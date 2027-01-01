package database

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// The rule under test (#151): a summary, title, layout, citation or answer
// computed from an older published transcript never appears, is stored as
// current, or is reused as context once a newer transcript is published. Only
// a committed replacement invalidates anything.

const (
	firstWords  = "We ship on Monday. Ana owns the launch."
	secondWords = "We ship on Friday. Ana owns the launch."
	placeholder = "recording-2026-12-31-10-00-00.wav"
)

type fenceFixture struct {
	t    *testing.T
	ctx  context.Context
	db   *DB
	user string
}

func forEachFenceProtocol(t *testing.T, run func(*fenceFixture)) {
	for _, proto := range segmentProtocols {
		t.Run(proto.name, func(t *testing.T) {
			t.Setenv("AUTOMATIC_AUDIO_ENRICHMENT_ENABLED", "false")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			t.Cleanup(cancel)
			f := &fenceFixture{t: t, ctx: ctx, db: openPostgresProtocolDB(t, proto.mode == pgx.QueryExecModeSimpleProtocol)}
			f.user = createPasswordTestUser(t, f.db)
			run(f)
		})
	}
}

func (f *fenceFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fenceFixture) exec(query string, args ...any) {
	f.t.Helper()
	_, err := f.db.ExecContext(f.ctx, query, args...)
	f.must(err)
}

// recording creates an owned recording whose first transcript is published.
func (f *fenceFixture) recording() string {
	f.t.Helper()
	id := f.pendingRecording()
	if err := f.publish(id, f.claimTranscription(id), firstWords); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fenceFixture) pendingRecording() string {
	f.t.Helper()
	id := insertTestAudioCtx(f.ctx, f.t, f.db, "pending")
	f.exec(`UPDATE audio_transcriptions SET user_id=$2, original_name=$3 WHERE id=$1`, id, f.user, placeholder)
	return id
}

func (f *fenceFixture) claimTranscription(id string) JobLease {
	f.t.Helper()
	lease := claimAudioLeaseForTestCtx(f.ctx, f.t, f.db, id, "speech/"+uuid.NewString())
	_, started, err := f.db.StartAudioTranscription(f.ctx, lease, id)
	f.must(err)
	if !started {
		f.t.Fatal("transcription did not start")
	}
	return lease
}

func (f *fenceFixture) retry(id string) JobLease {
	f.t.Helper()
	_, prepared, err := f.db.PrepareAudioRetranscriptionForActor(f.ctx,
		&models.AudioTranscription{ID: id, Status: "pending", ProcessingStage: "queued"}, &f.user, nil)
	f.must(err)
	if !prepared {
		f.t.Fatal("retry was not accepted")
	}
	return f.claimTranscription(id)
}

// publish returns an error instead of failing so a goroutine can call it.
func (f *fenceFixture) publish(id string, lease JobLease, words string) error {
	start, end := int64(0), int64(20_000)
	published, err := f.db.CompleteAudioTranscriptionWithSegmentsWithLease(f.ctx, lease, &models.AudioTranscription{
		ID: id, Duration: 20, Language: "en", TranscriptText: words, WordCount: len(strings.Fields(words)),
		Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
		OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "pending",
	}, []models.MediaSegment{{StartMS: &start, EndMS: &end, Text: words}})
	if err == nil && !published {
		err = errors.New("replacement was not published")
	}
	return err
}

func (f *fenceFixture) replace(id, words string) {
	f.t.Helper()
	f.must(f.publish(id, f.retry(id), words))
}

func (f *fenceFixture) audio(id string) *models.AudioTranscription {
	f.t.Helper()
	at, err := f.db.GetAudioTranscription(f.ctx, id)
	f.must(err)
	return at
}

// claim leases a derivative job, creating it if publication did not.
func (f *fenceFixture) claim(kind, id, payload string) JobLease {
	f.t.Helper()
	f.exec(`INSERT INTO background_jobs(job_type,resource_id,payload) VALUES($1,$2,$3::jsonb)
		ON CONFLICT (job_type,resource_id) WHERE status IN ('queued','running') DO NOTHING`, kind, id, payload)
	lease := JobLease{Owner: "derivative/" + uuid.NewString()}
	f.must(f.db.QueryRowContext(f.ctx, `UPDATE background_jobs
		SET status='running', attempts=1, locked_by=$3, lease_expires_at=clock_timestamp()+INTERVAL '1 minute'
		WHERE resource_id=$1 AND job_type=$2 AND status='queued' RETURNING id,lease_token`,
		id, kind, lease.Owner).Scan(&lease.JobID, &lease.Token))
	return lease
}

func (f *fenceFixture) session(itemType, itemID string) *models.TranscriptChatSession {
	f.t.Helper()
	session, err := f.db.GetOrCreateChatSession(f.ctx, itemType, itemID, &f.user, nil)
	f.must(err)
	cleanupLeaseFixture(f.t, f.db, `DELETE FROM transcript_chat_sessions WHERE id=$1`, session.ID)
	return session
}

func (f *fenceFixture) conversation(session *models.TranscriptChatSession) *ChatConversation {
	f.t.Helper()
	conversation, err := f.db.LoadChatConversation(f.ctx, session, 100, nil)
	f.must(err)
	return conversation
}

// answer builds a turn that cites the current passages of the given recordings.
func (f *fenceFixture) answer(session *models.TranscriptChatSession, text string, cite ...string) (*models.TranscriptChatMessage, *models.TranscriptChatMessage) {
	f.t.Helper()
	citations := []models.Citation{}
	for _, id := range cite {
		segments, err := f.db.ListMediaSegments(f.ctx, "audio", id)
		f.must(err)
		citations = append(citations, models.Citation{SegmentID: segments[0].ID, ItemType: "audio", ItemID: id})
	}
	encoded, err := json.Marshal(citations)
	f.must(err)
	return &models.TranscriptChatMessage{SessionID: session.ID, Role: "user", Content: "Q: " + text},
		&models.TranscriptChatMessage{SessionID: session.ID, Role: "assistant", Content: text, Citations: encoded}
}

func (f *fenceFixture) ask(session *models.TranscriptChatSession, text string, cite ...string) {
	f.t.Helper()
	sources := f.conversation(session).Sources
	question, answer := f.answer(session, text, cite...)
	f.must(f.db.SaveChatTurn(f.ctx, sources, question, answer))
}

func (f *fenceFixture) expect(session *models.TranscriptChatSession, current, superseded string) {
	f.t.Helper()
	conversation := f.conversation(session)
	join := func(messages []models.TranscriptChatMessage) string {
		var out []string
		for _, message := range messages {
			out = append(out, message.Content)
		}
		return strings.Join(out, "|")
	}
	if got := join(conversation.Current); got != current {
		f.t.Fatalf("current messages = %q, want %q", got, current)
	}
	if got := join(conversation.Superseded); got != superseded {
		f.t.Fatalf("superseded messages = %q, want %q", got, superseded)
	}
	for _, message := range conversation.Superseded {
		if string(message.Citations) != "[]" {
			f.t.Fatalf("superseded answer still cites replaced passages: %s", message.Citations)
		}
	}
}

// holdPublication starts an accepted replacement and stops it after it has
// locked and updated the recording but before it commits. That is the exact
// window in which a late result used to slip through.
func (f *fenceFixture) holdPublication(id string, lease JobLease, words string) (release func() error) {
	f.t.Helper()
	gate, err := f.db.BeginTxx(f.ctx, nil)
	f.must(err)
	f.t.Cleanup(func() { _ = gate.Rollback() })
	var pid int
	// replaceMediaSegmentsTx takes this lock after the recording is updated.
	f.must(gate.QueryRowContext(f.ctx,
		`SELECT pg_backend_pid() FROM (SELECT pg_advisory_xact_lock(hashtextextended($1, 0))::text OFFSET 0) AS held`,
		"audio:"+id).Scan(&pid))
	done := make(chan error, 1)
	go func() { done <- f.publish(id, lease, words) }()
	waitForFixtureLock(f.t, f.ctx, f.db, pid, done)
	return func() error {
		if err := gate.Commit(); err != nil {
			return err
		}
		return <-done
	}
}

// waitForWaiters returns once at least want sessions are blocked on a lock.
func (f *fenceFixture) waitForWaiters(want int) {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		f.must(f.db.GetContext(f.ctx, &waiting, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid)) > 0`))
		if waiting >= want {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%d sessions are waiting, want %d", waiting, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Each writer read the first transcript, then tries to save while the second
// is being committed. It must wait for that commit and then be refused.
func TestLateDerivativesAreRefusedDuringReplacement(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		type writer struct {
			name  string
			read  func(f *fenceFixture, id string) (write func() error)
			wants error
			// A new summary request sees the retry and is turned away at
			// once. Only a saved read from before the retry can race.
			immediate bool
		}
		writers := []writer{
			{name: "summary", wants: ErrSummaryLeaseLost, read: func(f *fenceFixture, id string) func() error {
				f.exec(`UPDATE audio_transcriptions SET summary_status='processing' WHERE id=$1`, id)
				lease, at := f.claim("audio_summary", id, `{}`), f.audio(id)
				// A retry is only admitted once no summary is pending. An
				// automatic job can still be running after its row settled.
				f.exec(`UPDATE audio_transcriptions SET summary_status='completed', summary_text='Ships Monday.' WHERE id=$1`, id)
				at.SummaryText, at.SummaryStatus = "Ships Monday.", "completed"
				return func() error { return f.db.UpdateAudioSummary(f.ctx, at, SummaryLease(lease)) }
			}},
			{name: "title", wants: ErrSummaryLeaseLost, read: func(f *fenceFixture, id string) func() error {
				lease, at := f.claim("audio_summary", id, `{"title_only":true,"title_source":"`+placeholder+`"}`), f.audio(id)
				return func() error {
					return f.db.SaveGeneratedAudioTitle(f.ctx, SummaryLease(lease), id, at.SourceRevision, placeholder, "Monday launch")
				}
			}},
			{name: "layout", wants: ErrJobLeaseLost, read: func(f *fenceFixture, id string) func() error {
				lease, at := f.claim("audio_transcript_formatting", id, `{}`), f.audio(id)
				return func() error {
					return f.db.CompleteAudioTranscriptFormattingWithLease(f.ctx, lease, id, at.SourceRevision, at.TranscriptText, "local", "v1")
				}
			}},
			{name: "summary request", wants: ErrAudioSummaryNotQueueable, immediate: true, read: func(f *fenceFixture, id string) func() error {
				f.exec(`UPDATE audio_transcriptions SET summary_status='completed', summary_text='Ships Monday.' WHERE id=$1`, id)
				at := f.audio(id)
				at.SummaryStatus = "pending"
				return func() error { return f.db.QueueAudioSummary(f.ctx, at, []byte(`{"length":"medium"}`), "") }
			}},
			{name: "item answer", wants: ErrChatSourceChanged, read: func(f *fenceFixture, id string) func() error {
				session := f.session("audio", id)
				sources := f.conversation(session).Sources
				question, answer := f.answer(session, "Monday", id)
				return func() error { return f.db.SaveChatTurn(f.ctx, sources, question, answer) }
			}},
			{name: "collection answer", wants: ErrChatSourceChanged, read: func(f *fenceFixture, id string) func() error {
				session := f.collection(id)
				sources := f.conversation(session).Sources
				question, answer := f.answer(session, "Monday", id)
				return func() error { return f.db.SaveChatTurn(f.ctx, sources, question, answer) }
			}},
		}
		for _, w := range writers {
			for _, timing := range []string{"while the replacement commits", "after the replacement commits"} {
				f.t.Run(w.name+" "+timing, func(t *testing.T) {
					f := *f
					f.t = t
					id := f.recording()
					write := w.read(&f, id)
					lease := f.retry(id)
					var err error
					if timing == "after the replacement commits" {
						f.must(f.publish(id, lease, secondWords))
						err = write()
					} else {
						release := f.holdPublication(id, lease, secondWords)
						result := make(chan error, 1)
						go func() { result <- write() }()
						if !w.immediate {
							f.waitForWaiters(2)
						}
						f.must(release())
						err = <-result
					}
					if !errors.Is(err, w.wants) {
						t.Fatalf("late write returned %v, want %v", err, w.wants)
					}
					at := f.audio(id)
					if at.SourceRevision != 2 || at.TranscriptText != secondWords || at.SummaryText != "" || at.SummaryStatus != "none" ||
						at.FormattedTranscript != "" || at.FormattingStatus != "pending" || at.OriginalName != placeholder {
						t.Fatalf("a late result reached the new transcript: %+v", at)
					}
					var messages int
					f.must(f.db.GetContext(f.ctx, &messages, `SELECT count(*) FROM transcript_chat_messages m
						JOIN transcript_chat_sessions s ON s.id=m.session_id WHERE s.user_id=$1`, f.user))
					if messages != 0 {
						t.Fatalf("a late answer was stored: %d messages", messages)
					}
				})
			}
		}
	})
}

// The revision alone must refuse a late result, without help from the lease
// that publication happens to revoke.
func TestRevisionRefusesDerivativesWithLiveLease(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		id := f.recording()
		f.exec(`UPDATE audio_transcriptions SET summary_status='processing' WHERE id=$1`, id)
		at := f.audio(id)
		summaryLease := SummaryLease(f.claim("audio_summary", id, `{}`))
		layoutLease := f.claim("audio_transcript_formatting", id, `{}`)
		f.exec(`UPDATE audio_transcriptions SET source_revision=source_revision+1 WHERE id=$1`, id)

		at.SummaryText, at.SummaryStatus = "Ships Monday.", "completed"
		for name, err := range map[string]error{
			"summary": f.db.UpdateAudioSummary(f.ctx, at, summaryLease),
			"title":   f.db.SaveGeneratedAudioTitle(f.ctx, summaryLease, id, at.SourceRevision, placeholder, "Monday launch"),
			"layout":  f.db.CompleteAudioTranscriptFormattingWithLease(f.ctx, layoutLease, id, at.SourceRevision, firstWords, "local", "v1"),
		} {
			if !errors.Is(err, ErrSourceSuperseded) {
				f.t.Errorf("%s returned %v, want ErrSourceSuperseded", name, err)
			}
		}
		if got := f.audio(id); got.SummaryText != "" || got.OriginalName != placeholder || got.FormattedTranscript != "" {
			f.t.Fatalf("a superseded result was saved: %+v", got)
		}
	})
}

// The other order: results saved in time are cleared by the replacement.
func TestReplacementClearsSavedDerivatives(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		f.t.Setenv("AUTOMATIC_AUDIO_ENRICHMENT_ENABLED", "true")
		id := f.recording()
		lease := SummaryLease(f.claim("audio_summary", id, `{}`))
		at := f.audio(id)
		f.must(f.db.StartAudioSummary(f.ctx, lease, id))
		at.SummaryText, at.SummaryStatus = "Ships Monday.", "completed"
		f.must(f.db.UpdateAudioSummary(f.ctx, at, lease))
		f.must(f.db.SaveGeneratedAudioTitle(f.ctx, lease, id, at.SourceRevision, placeholder, "Monday launch"))
		layout := f.claim("audio_transcript_formatting", id, `{}`)
		f.must(f.db.CompleteAudioTranscriptFormattingWithLease(f.ctx, layout, id, at.SourceRevision, firstWords, "local", "v1"))
		if saved := f.audio(id); saved.SummaryText == "" || saved.OriginalName != "Monday launch" || saved.FormattedTranscript != firstWords {
			f.t.Fatalf("results from the current transcript were not saved: %+v", saved)
		}

		f.replace(id, secondWords)
		got := f.audio(id)
		if got.SummaryText != "" || got.SummaryStatus != "pending" || got.FormattedTranscript != "" || got.OriginalName != placeholder {
			f.t.Fatalf("replacement kept results from the earlier transcript: %+v", got)
		}
		// The fresh job can title the recording again only from its placeholder.
		var source string
		f.must(f.db.GetContext(f.ctx, &source, `SELECT payload->>'title_source' FROM background_jobs
			WHERE resource_id=$1 AND job_type='audio_summary' AND status='queued'`, id))
		if source != placeholder {
			f.t.Fatalf("new title job starts from %q", source)
		}
		fresh := SummaryLease(f.claim("audio_summary", id, `{}`))
		f.must(f.db.SaveGeneratedAudioTitle(f.ctx, fresh, id, got.SourceRevision, placeholder, "Friday launch"))
		if name := f.audio(id).OriginalName; name != "Friday launch" {
			f.t.Fatalf("title from the current transcript = %q", name)
		}
	})
}

func TestUserRenameSurvivesReplacement(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		rename := func(id string) error {
			_, err := f.db.RenameAudioTranscriptionForActor(f.ctx, id, &f.user, nil, "Board review")
			return err
		}
		// Every case starts with an automatic title, which a replacement
		// would otherwise put back to the placeholder.
		titled := func() string {
			id := f.recording()
			lease := SummaryLease(f.claim("audio_summary", id, `{"title_source":"`+placeholder+`"}`))
			f.must(f.db.SaveGeneratedAudioTitle(f.ctx, lease, id, 1, placeholder, "Monday launch"))
			return id
		}
		check := func(name, id string) {
			if got := f.audio(id); got.OriginalName != "Board review" || !got.TitleManuallySet || got.SourceRevision != 2 {
				f.t.Fatalf("%s: rename lost: %+v", name, got)
			}
		}

		before := titled()
		f.must(rename(before))
		f.replace(before, secondWords)
		check("renamed before", before)

		during := titled()
		release := f.holdPublication(during, f.retry(during), secondWords)
		renamed := make(chan error, 1)
		go func() { renamed <- rename(during) }()
		f.waitForWaiters(2)
		f.must(release())
		f.must(<-renamed)
		check("renamed while the replacement commits", during)

		// The rename holds the row, so publication read the old name first.
		ahead := titled()
		lease := f.retry(ahead)
		tx, err := f.db.BeginTxx(f.ctx, nil)
		f.must(err)
		defer tx.Rollback()
		_, err = tx.ExecContext(f.ctx, `UPDATE audio_transcriptions SET original_name='Board review', title_manually_set=true WHERE id=$1`, ahead)
		f.must(err)
		published := make(chan error, 1)
		go func() { published <- f.publish(ahead, lease, secondWords) }()
		f.waitForWaiters(1)
		f.must(tx.Commit())
		f.must(<-published)
		check("replacement waits for the rename", ahead)

		// A file name that was never generated is nobody's to change either.
		named := f.recording()
		f.exec(`UPDATE audio_transcriptions SET original_name='Interview with Ben.m4a' WHERE id=$1`, named)
		f.exec(`INSERT INTO background_jobs(job_type,resource_id,payload,status) VALUES('audio_summary',$1,'{"title_source":"Interview with Ben.m4a"}','completed')`, named)
		f.replace(named, secondWords)
		if name := f.audio(named).OriginalName; name != "Interview with Ben.m4a" {
			f.t.Fatalf("uploaded file name became %q", name)
		}
	})
}

func (f *fenceFixture) collection(audioIDs ...string) *models.TranscriptChatSession {
	f.t.Helper()
	var id string
	f.must(f.db.QueryRowContext(f.ctx, `INSERT INTO collections(name,user_id) VALUES('Launch',$1) RETURNING id`, f.user).Scan(&id))
	cleanupLeaseFixture(f.t, f.db, `DELETE FROM collections WHERE id=$1`, id)
	for _, audioID := range audioIDs {
		f.exec(`INSERT INTO collection_items(collection_id,item_type,item_id) VALUES($1,'audio',$2)`, id, audioID)
	}
	return f.session("collection", id)
}

func TestReplacementSupersedesEarlierAnswers(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		id, other := f.recording(), f.recording()
		item, both, unrelated := f.session("audio", id), f.collection(id, other), f.collection(other)
		f.ask(item, "Monday", id)
		// The collection answer does not cite the recording that changes. It
		// was still one of the recordings the question covered.
		f.ask(both, "Ana", other)
		f.ask(unrelated, "Ana", other)

		// Starting, rejecting or stopping a retry changes nothing.
		unchanged := func(when string) {
			f.t.Helper()
			f.expect(item, "Q: Monday|Monday", "")
			f.expect(both, "Q: Ana|Ana", "")
			if f.audio(id).SourceRevision != 1 {
				f.t.Fatalf("%s advanced the revision", when)
			}
		}
		lease := f.retry(id)
		unchanged("starting a retry")
		_, err := f.db.RejectAudioReplacementWithLease(f.ctx, lease, id, "Some speech was missing.")
		f.must(err)
		unchanged("a rejected retry")
		f.retry(id)
		_, err = f.db.CancelAudioTranscriptionForActor(f.ctx, id, &f.user, nil, "stopped")
		f.must(err)
		unchanged("a stopped retry")

		f.replace(id, secondWords)
		f.expect(item, "", "Q: Monday|Monday")
		f.expect(both, "", "Q: Ana|Ana")
		f.expect(unrelated, "Q: Ana|Ana", "")
		for _, message := range f.conversation(item).Superseded {
			if message.SourceUntracked {
				f.t.Errorf("recorded %s message is marked as untracked", message.Role)
			}
		}

		// The recording still has the one conversation it had.
		if again := f.session("audio", id); again.ID != item.ID {
			f.t.Fatalf("replacement started conversation %s, want %s", again.ID, item.ID)
		}
		f.ask(item, "Friday", id)
		f.ask(both, "Friday", id)
		f.expect(item, "Q: Friday|Friday", "Q: Monday|Monday")
		f.expect(both, "Q: Friday|Friday", "Q: Ana|Ana")
	})
}

// An answer that races the replacement is refused, and the conversation it was
// asked in is still there with its earlier answers set aside (#194).
func TestAnswerRacingReplacementLeavesKeptConversationAlone(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		id := f.recording()
		session := f.session("audio", id)
		f.ask(session, "Monday", id)
		sources := f.conversation(session).Sources
		question, answer := f.answer(session, "Still Monday", id)

		release := f.holdPublication(id, f.retry(id), secondWords)
		saved := make(chan error, 1)
		go func() { saved <- f.db.SaveChatTurn(f.ctx, sources, question, answer) }()
		f.waitForWaiters(2)
		f.must(release())
		if err := <-saved; !errors.Is(err, ErrChatSourceChanged) {
			f.t.Fatalf("racing answer returned %v, want ErrChatSourceChanged", err)
		}
		f.expect(session, "", "Q: Monday|Monday")
	})
}

// A retry that has only started must not cost anyone the answer they are
// waiting for: the published transcript is still the one it came from.
func TestAnswerInFlightSurvivesRetryThatIsNotPublished(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		id := f.recording()
		session := f.session("audio", id)
		sources := f.conversation(session).Sources
		question, answer := f.answer(session, "Monday", id)
		lease := f.retry(id)
		f.must(f.db.SaveChatTurn(f.ctx, sources, question, answer))
		_, err := f.db.RejectAudioReplacementWithLease(f.ctx, lease, id, "Some speech was missing.")
		f.must(err)
		f.expect(session, "Q: Monday|Monday", "")
	})
}

// Answers come back in the order they were written, and a question and its
// answer are saved in one transaction. Both would get the same timestamp from
// NOW(), which leaves their order to chance.
func TestChatTurnKeepsQuestionBeforeAnswer(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		id := f.recording()
		session := f.session("audio", id)
		question, answer := f.answer(session, "Monday", id)
		f.must(f.db.SaveChatTurn(f.ctx, f.conversation(session).Sources, question, answer))
		if !question.CreatedAt.Before(answer.CreatedAt) {
			f.t.Fatalf("question saved at %s, answer at %s", question.CreatedAt, answer.CreatedAt)
		}
		f.expect(session, "Q: Monday|Monday", "")
	})
}

// The revision check and the write are one step only while the row stays
// locked. A revoked lease normally hides a missing lock, so this asks for the
// lock directly.
func TestRevisionCheckHoldsTheRecording(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		id := f.recording()
		tx, err := f.db.BeginTxx(f.ctx, nil)
		f.must(err)
		defer tx.Rollback()
		f.must(requireAudioRevisionTx(f.ctx, tx, id, 1))
		_, err = f.db.ExecContext(f.ctx, `SELECT id FROM audio_transcriptions WHERE id=$1 FOR NO KEY UPDATE NOWAIT`, id)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			f.t.Fatalf("a publication could get the row after the check: %v", err)
		}
	})
}

// saveUnrecorded stores a turn the way servers from before this change do:
// two separate inserts, and nothing about the transcript they used.
func (f *fenceFixture) saveUnrecorded(question, answer *models.TranscriptChatMessage) {
	f.t.Helper()
	for _, message := range []*models.TranscriptChatMessage{question, answer} {
		citations := message.Citations
		if len(citations) == 0 {
			citations = json.RawMessage(`[]`)
		}
		f.exec(`INSERT INTO transcript_chat_messages(session_id,role,content,model_used,citations) VALUES($1,$2,$3,'',$4)`,
			message.SessionID, message.Role, message.Content, citations)
	}
}

// During a rolling deploy an old instance reads the old words, a new one
// publishes the replacement, and then the old one saves its answer. Nothing in
// the row says so, and its timestamp is the newest of all (#151).
func TestAnswerWithoutRecordedSourcesFailsSafe(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		t := f.t
		t.Run("saved by an old instance after the replacement", func(t *testing.T) {
			f := *f
			f.t = t
			id, other := f.recording(), f.recording()
			item, cites, shares := f.session("audio", id), f.collection(id, other), f.collection(id, other)
			late := func(session *models.TranscriptChatSession, cite string) func() {
				question, answer := f.answer(session, "Monday", cite)
				return func() { f.saveUnrecorded(question, answer) }
			}
			saves := []func(){late(item, id), late(cites, id), late(shares, other)}
			f.replace(id, secondWords)
			for _, save := range saves {
				save()
			}
			for _, session := range []*models.TranscriptChatSession{item, cites, shares} {
				f.expect(session, "", "Q: Monday|Monday")
				f.ask(session, "Friday", id)
				f.expect(session, "Q: Friday|Friday", "Q: Monday|Monday")
			}
		})
		t.Run("recording that was never replaced", func(t *testing.T) {
			f := *f
			f.t = t
			tracked, untracked := f.recording(), f.recording()
			f.exec(`UPDATE audio_transcriptions SET source_revision=0 WHERE id=$1`, untracked)
			for _, id := range []string{tracked, untracked} {
				session := f.session("audio", id)
				f.saveUnrecorded(f.answer(session, "Monday", id))
				f.expect(session, "Q: Monday|Monday", "")
			}
			// The first tracked publication replaces the untracked words.
			session := f.session("audio", untracked)
			f.replace(untracked, secondWords)
			f.expect(session, "", "Q: Monday|Monday")
		})
		t.Run("replaced by an old instance before this release", func(t *testing.T) {
			// That step took an untracked transcript to revision 1.
			f := *f
			f.t = t
			id := f.recording()
			session := f.session("audio", id)
			f.saveUnrecorded(f.answer(session, "Monday", id))
			f.replacePassages(id, secondWords)
			f.expect(session, "", "Q: Monday|Monday")
		})
		t.Run("passages filled in later", func(t *testing.T) {
			// They are newer than the answer, and nothing was replaced.
			f := *f
			f.t = t
			id := f.recording()
			f.exec(`UPDATE audio_transcriptions SET source_revision=0 WHERE id=$1`, id)
			tx, err := f.db.BeginTxx(f.ctx, nil)
			f.must(err)
			defer tx.Rollback()
			f.must(replaceMediaSegmentsTx(f.ctx, tx, "audio", id, nil))
			f.must(tx.Commit())
			session := f.session("audio", id)
			f.saveUnrecorded(f.answer(session, "Monday"))
			f.must(f.db.EnsureLegacyMediaSegments(f.ctx, "audio", id, firstWords, []models.MediaSegment{{Text: firstWords}}, nil))
			f.expect(session, "Q: Monday|Monday", "")
		})
		t.Run("old answer between a recorded question and its answer", func(t *testing.T) {
			// The sources of a turn must not vouch for a stranger.
			f := *f
			f.t = t
			id := f.recording()
			session := f.session("audio", id)
			_, stray := f.answer(session, "Monday", id)
			f.replace(id, secondWords)
			f.ask(session, "Friday", id)
			f.exec(`INSERT INTO transcript_chat_messages(session_id,role,content,citations,created_at)
				SELECT $1,'assistant',$2,$3,created_at + INTERVAL '1 microsecond' FROM transcript_chat_messages
				WHERE session_id=$1 AND role='user'`, session.ID, stray.Content, stray.Citations)
			f.exec(`UPDATE transcript_chat_messages SET created_at=created_at + INTERVAL '1 second' WHERE session_id=$1 AND content='Friday'`, session.ID)
			f.expect(session, "Q: Friday|Friday", "Monday")
		})
	})
}

// The recorded sources share a column with citations. They must survive in the
// database and never reach a client.
func TestRecordedSourcesStayInternal(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		id := f.recording()
		session := f.session("audio", id)
		question, answer := f.answer(session, "Monday", id)
		f.must(f.db.SaveChatTurn(f.ctx, f.conversation(session).Sources, question, answer))
		saved := f.conversation(session).Current
		for name, got := range map[string]json.RawMessage{"saved": question.Citations, "read": saved[0].Citations} {
			if string(got) != "[]" {
				f.t.Errorf("%s question exposes %s", name, got)
			}
		}
		if !strings.Contains(string(saved[1].Citations), id) || strings.Contains(string(saved[1].Citations), "source_revision") {
			f.t.Errorf("answer citations = %s", saved[1].Citations)
		}
		var records []chatSourceRecord
		var stored json.RawMessage
		f.must(f.db.GetContext(f.ctx, &stored, `SELECT citations FROM transcript_chat_messages WHERE id=$1`, question.ID))
		f.must(json.Unmarshal(stored, &records))
		if len(records) != 1 || records[0].ItemID != id || *records[0].Revision != 1 || records[0].AnswerID != answer.ID {
			f.t.Errorf("stored sources = %s", stored)
		}
	})
}

// A server from before #194 publishes by locking the recording and then
// deleting its conversation, and it can still run during a rolling deploy.
// Account deletion goes the other way. A turn being saved must not deadlock
// with either, because the victim could be the publication, after the
// transcription was already paid for.
func TestSavingATurnDoesNotDeadlock(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		t := f.t
		start := func(f *fenceFixture) (id string, session *models.TranscriptChatSession, save func() <-chan error) {
			id = f.recording()
			session = f.session("audio", id)
			sources := f.conversation(session).Sources
			question, answer := f.answer(session, "Monday", id)
			return id, session, func() <-chan error {
				done := make(chan error, 1)
				go func() { done <- f.db.SaveChatTurn(f.ctx, sources, question, answer) }()
				return done
			}
		}
		t.Run("publication that deletes the conversation", func(t *testing.T) {
			f := *f
			f.t = t
			id, session, save := start(&f)
			tx, err := f.db.BeginTxx(f.ctx, nil)
			f.must(err)
			defer tx.Rollback()
			_, err = tx.ExecContext(f.ctx, `UPDATE audio_transcriptions SET source_revision=source_revision+1 WHERE id=$1`, id)
			f.must(err)
			saved := save()
			f.waitForWaiters(1)
			if _, err := tx.ExecContext(f.ctx, `DELETE FROM transcript_chat_sessions WHERE id=$1`, session.ID); err != nil {
				t.Fatalf("publication was stopped: %v", err)
			}
			f.must(tx.Commit())
			if err := <-saved; !errors.Is(err, ErrChatSourceChanged) {
				t.Fatalf("late answer returned %v", err)
			}
		})
		t.Run("account deletion", func(t *testing.T) {
			f := *f
			f.t = t
			id, session, save := start(&f)
			tx, err := f.db.BeginTxx(f.ctx, nil)
			f.must(err)
			defer tx.Rollback()
			_, err = tx.ExecContext(f.ctx, `DELETE FROM transcript_chat_sessions WHERE id=$1`, session.ID)
			f.must(err)
			saved := save()
			// Long enough to reach the conversation. A version that waits
			// there is holding the recording by now.
			time.Sleep(150 * time.Millisecond)
			if _, err := tx.ExecContext(f.ctx, `SELECT id FROM audio_transcriptions WHERE id=$1 FOR UPDATE`, id); err != nil {
				t.Fatalf("account deletion was stopped: %v", err)
			}
			f.must(tx.Rollback())
			// The conversation is free again, so the same turn goes through.
			if err := <-saved; err != nil {
				t.Fatalf("turn was not saved after the wait: %v", err)
			}
			f.expect(session, "Q: Monday|Monday", "")
		})
	})
}

// The operator runs this SQL from the document, so the tests do too.
func rollbackCleanupSQL(t *testing.T) string {
	t.Helper()
	document, err := os.ReadFile(filepath.Join("..", "..", "docs", "PROCESSING_LEASE_FENCING.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(document), "<!-- rollback-cleanup:")
	_, rest, _ = strings.Cut(rest, "```sql\n")
	cleanup, _, found := strings.Cut(rest, "```")
	if !found {
		t.Fatal("rollback cleanup not found in the document")
	}
	return cleanup
}

func TestRollbackCleanupRemovesOutOfDateAnswers(t *testing.T) {
	cleanup := rollbackCleanupSQL(t)
	forEachFenceProtocol(t, func(f *fenceFixture) {
		// It covers every recording in the database, so never commit it.
		clean := func(check func(tx *sqlx.Tx)) {
			f.t.Helper()
			tx, err := f.db.BeginTxx(f.ctx, nil)
			f.must(err)
			defer tx.Rollback()
			// A second run must leave what the first one left.
			for range 2 {
				_, err = tx.ExecContext(f.ctx, cleanup)
				f.must(err)
				check(tx)
			}
		}
		expect := func(tx *sqlx.Tx, name string, session *models.TranscriptChatSession, want string) {
			f.t.Helper()
			var out []string
			f.must(tx.SelectContext(f.ctx, &out, `SELECT content FROM transcript_chat_messages WHERE session_id=$1 ORDER BY created_at`, session.ID))
			if got := strings.Join(out, "|"); got != want {
				f.t.Errorf("%s keeps %q, want %q", name, got, want)
			}
		}

		citations := func(tx *sqlx.Tx, role string, session *models.TranscriptChatSession) string {
			f.t.Helper()
			var out string
			f.must(tx.GetContext(f.ctx, &out, `SELECT COALESCE(string_agg(citations::text, '|' ORDER BY created_at), '')
				FROM transcript_chat_messages WHERE session_id=$1 AND role=$2`, session.ID, role))
			return out
		}

		replaced, steady := f.recording(), f.recording()
		item, kept, both := f.session("audio", replaced), f.session("audio", steady), f.collection(replaced)
		f.ask(item, "Monday", replaced)
		// An answer without a record goes stale with the recording too.
		f.saveUnrecorded(f.answer(item, "Older Monday", replaced))
		f.ask(kept, "Ana", steady)
		f.saveUnrecorded(f.answer(kept, "Older server", steady))
		f.ask(both, "Monday", replaced)
		f.replace(replaced, secondWords)
		f.ask(item, "Friday", replaced)
		// Only a question carries records. An answer that happens to hold the
		// same fields is not one, and its citations are never cleared.
		f.exec(`UPDATE transcript_chat_messages SET citations=jsonb_set(citations, '{0,source_revision}', '0')
			WHERE session_id=$1 AND role='assistant' AND content='Ana'`, kept.ID)
		// A PDF never changes, so its chat only loses the record.
		pdf := f.session("pdf", f.item("pdf", &f.user, nil))
		f.ask(pdf, "From the PDF", steady)
		sessions := []*models.TranscriptChatSession{item, kept, both, pdf}
		before, err := f.db.BeginTxx(f.ctx, nil)
		f.must(err)
		defer before.Rollback()
		answers := map[string]string{}
		for _, session := range sessions {
			if stored := citations(before, "user", session); !strings.Contains(stored, "answer_id") {
				f.t.Fatalf("fixture has no source record to clear: %s", stored)
			}
			answers[session.ID] = citations(before, "assistant", session)
		}
		f.must(before.Rollback())
		// The cleanup deletes the first two answers in item, so only its
		// last one has citations to keep.
		answers[item.ID] = answers[item.ID][strings.LastIndex(answers[item.ID], "|")+1:]
		clean(func(tx *sqlx.Tx) {
			// The older server returns this column as it is stored.
			for session, want := range map[*models.TranscriptChatSession]string{item: "[]", kept: "[]|[]", both: "[]", pdf: "[]"} {
				if got := citations(tx, "user", session); got != want {
					f.t.Errorf("%s questions keep %s, want %s", session.ItemType, got, want)
				}
				got := citations(tx, "assistant", session)
				if got != answers[session.ID] || !strings.Contains(got, "segment_id") {
					f.t.Errorf("%s answers cite %s, want %s", session.ItemType, got, answers[session.ID])
				}
			}
			expect(tx, "replaced recording", item, "Q: Friday|Friday")
			expect(tx, "unchanged recording", kept, "Q: Ana|Ana|Q: Older server|Older server")
			expect(tx, "collection", both, "Q: Monday|Monday")
			expect(tx, "PDF", pdf, "Q: From the PDF|From the PDF")
		})

		// Citations that are not a list must not stop the cleanup.
		odd := f.session("audio", steady)
		for _, value := range []string{`null`, `{}`, `"text"`} {
			f.exec(`INSERT INTO transcript_chat_messages(session_id,role,content,citations) VALUES($1,'user','odd',$2::jsonb)`, odd.ID, value)
		}
		clean(func(tx *sqlx.Tx) {
			expect(tx, "odd citations", odd, "Q: Ana|Ana|Q: Older server|Older server|odd|odd|odd")
			if got := citations(tx, "user", odd); got != "[]|[]|[]|[]|[]" {
				f.t.Errorf("odd citations become %s", got)
			}
		})
		f.exec(`DELETE FROM transcript_chat_messages WHERE session_id=$1 AND content='odd'`, odd.ID)

		// Nothing asked since the last replacement leaves nothing to show.
		f.replace(replaced, firstWords)
		clean(func(tx *sqlx.Tx) { expect(tx, "recording replaced twice", item, "") })

		// The cleanup repeats unrecordedItemAnswerIsStale in SQL. Every case
		// must keep exactly what this server shows as current.
		for _, c := range []struct {
			name string
			then func(id string)
			want string
		}{
			{"first result", func(string) {}, "Q: Monday|Monday"},
			{"untracked, with passages filled in later", func(id string) {
				f.exec(`UPDATE audio_transcriptions SET source_revision=0 WHERE id=$1`, id)
				f.replacePassages(id, firstWords)
			}, "Q: Monday|Monday"},
			{"replaced by an old server", func(id string) { f.replacePassages(id, secondWords) }, ""},
			{"replaced by an old server, without passages", func(id string) {
				tx, err := f.db.BeginTxx(f.ctx, nil)
				f.must(err)
				defer tx.Rollback()
				f.must(replaceMediaSegmentsTx(f.ctx, tx, "audio", id, nil))
				f.must(tx.Commit())
			}, ""},
			{"replaced", func(id string) { f.replace(id, secondWords) }, ""},
			{"untracked, then replaced", func(id string) {
				f.exec(`UPDATE audio_transcriptions SET source_revision=0 WHERE id=$1`, id)
				f.replace(id, secondWords)
			}, ""},
		} {
			id := f.recording()
			session := f.session("audio", id)
			f.saveUnrecorded(f.answer(session, "Monday", id))
			c.then(id)
			set := "Q: Monday|Monday"
			if c.want != "" {
				set = ""
			}
			f.expect(session, c.want, set)
			clean(func(tx *sqlx.Tx) { expect(tx, "unrecorded answer, "+c.name, session, c.want) })
		}
	})
}

// isolated moves the fixture to a schema of its own, where a test can commit
// the cleanup without touching the recordings of other tests.
func (f *fenceFixture) isolated(mode pgx.QueryExecMode) (fixture *fenceFixture, databaseURL string) {
	f.t.Helper()
	schema := "rollback_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	f.exec(`CREATE SCHEMA ` + schema)
	admin := f.db
	t := f.t
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Errorf("drop rollback schema: %v", err)
		}
	})
	target, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	f.must(err)
	query := target.Query()
	query.Set("search_path", schema)
	target.RawQuery = query.Encode()
	db, _ := openTracedPostgresDB(t, target.String(), mode, 0)
	f.must(db.RunMigrations(filepath.Join("..", "..", "migrations")))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return &fenceFixture{t: t, ctx: ctx, db: db, user: createPasswordTestUser(t, db)}, target.String()
}

// Clearing the records also removes the proof that an answer is current. The
// cleanup must still be safe to repeat after that, whatever ran in between.
func TestRollbackCleanupCanRunAgain(t *testing.T) {
	cleanup := rollbackCleanupSQL(t)
	for _, proto := range segmentProtocols {
		t.Run(proto.name, func(t *testing.T) {
			t.Setenv("AUTOMATIC_AUDIO_ENRICHMENT_ENABLED", "false")
			outer := &fenceFixture{t: t, ctx: t.Context(), db: openPostgresProtocolDB(t, proto.mode == pgx.QueryExecModeSimpleProtocol)}
			f, databaseURL := outer.isolated(proto.mode)

			// Run it like an operator does: one connection, no transaction.
			config, err := pgx.ParseConfig(databaseURL)
			f.must(err)
			config.DefaultQueryExecMode = proto.mode
			var notice string
			config.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { notice = n.Message }
			operator, err := pgx.ConnectConfig(f.ctx, config)
			f.must(err)
			t.Cleanup(func() { _ = operator.Close(context.Background()) })
			clean := func(when, counts string) {
				t.Helper()
				notice = ""
				_, err := operator.Exec(f.ctx, cleanup)
				f.must(err)
				if want := "chat rollback cleanup: " + counts; notice != want {
					t.Errorf("%s: notice %q, want %q", when, notice, want)
				}
			}
			stored := func(when string, session *models.TranscriptChatSession, want string) {
				t.Helper()
				var got string
				f.must(f.db.GetContext(f.ctx, &got, `SELECT COALESCE(string_agg(content, '|' ORDER BY created_at), '')
					FROM transcript_chat_messages WHERE session_id=$1`, session.ID))
				if got != want {
					t.Errorf("%s: stored %q, want %q", when, got, want)
				}
			}

			id, silent := f.recording(), f.recording()
			session := f.session("audio", id)
			f.ask(session, "Monday", id)
			f.replace(id, secondWords)
			f.replace(silent, secondWords)
			f.ask(session, "Friday", id)

			// A failure halfway leaves everything as it was. Otherwise the
			// next run would have no records to go by.
			f.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
			f.exec(`CREATE TRIGGER refuse BEFORE UPDATE ON audio_transcriptions FOR EACH ROW EXECUTE FUNCTION refuse()`)
			if _, err := operator.Exec(f.ctx, cleanup); err == nil {
				t.Error("cleanup did not reach its last step")
			}
			f.exec(`DROP TRIGGER refuse ON audio_transcriptions`)
			f.expect(session, "Q: Friday|Friday", "Q: Monday|Monday")

			clean("first run", "deleted 2 messages, cleared 1 questions, restarted 2 recordings")
			stored("first run", session, "Q: Friday|Friday")
			clean("second run", "deleted 0 messages, cleared 0 questions, restarted 0 recordings")
			stored("second run", session, "Q: Friday|Friday")

			// The older server answers, also about a recording that had been
			// replaced without a conversation. Those answers are current.
			first := f.session("audio", silent)
			f.saveUnrecorded(f.answer(session, "Older", id))
			f.saveUnrecorded(f.answer(first, "Older", silent))
			clean("after the older server", "deleted 0 messages, cleared 0 questions, restarted 0 recordings")
			stored("after the older server", session, "Q: Friday|Friday|Q: Older|Older")
			stored("after the older server", first, "Q: Older|Older")

			// It also replaces a transcript its own way: one revision up, and
			// the conversation is gone.
			f.exec(`DELETE FROM transcript_chat_sessions WHERE id=$1`, first.ID)
			f.exec(`UPDATE audio_transcriptions SET source_revision=source_revision+1 WHERE id=$1`, silent)
			f.replacePassages(silent, firstWords)
			first = f.session("audio", silent)
			f.saveUnrecorded(f.answer(first, "Monday again", silent))
			clean("after the older server replaced", "deleted 0 messages, cleared 0 questions, restarted 1 recordings")
			stored("after the older server replaced", first, "Q: Monday again|Monday again")

			// Rolled forward: what was kept is current until the next
			// replacement, and then the cleanup removes it.
			f.expect(session, "Q: Friday|Friday|Q: Older|Older", "")
			f.ask(session, "Ana", id)
			f.replace(id, firstWords)
			f.expect(session, "", "Q: Friday|Friday|Q: Older|Older|Q: Ana|Ana")
			f.ask(session, "Monday once more", id)
			clean("second rollback", "deleted 6 messages, cleared 1 questions, restarted 1 recordings")
			stored("second rollback", session, "Q: Monday once more|Monday once more")
			clean("second rollback, run again", "deleted 0 messages, cleared 0 questions, restarted 0 recordings")
			stored("second rollback, run again", session, "Q: Monday once more|Monday once more")
			stored("second rollback, run again", first, "Q: Monday again|Monday again")
		})
	}
}

func TestCollectionAnswerSourceRules(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		t := f.t
		t.Run("a first transcript replaces nothing", func(t *testing.T) {
			f := *f
			f.t = t
			ready, pending := f.recording(), f.pendingRecording()
			session := f.collection(ready, pending)
			f.ask(session, "Monday", ready)
			sources := f.conversation(session).Sources
			question, answer := f.answer(session, "Ana", ready)
			f.must(f.publish(pending, f.claimTranscription(pending), firstWords))
			f.must(f.db.SaveChatTurn(f.ctx, sources, question, answer))
			f.expect(session, "Q: Monday|Monday|Q: Ana|Ana", "")
		})
		t.Run("a recording that is being retried still counts", func(t *testing.T) {
			// Its words are left out of new evidence, but earlier answers
			// about it are in the history the model sees.
			f := *f
			f.t = t
			steady, retried := f.recording(), f.recording()
			session := f.collection(steady, retried)
			f.ask(session, "Monday", retried)
			lease := f.retry(retried)
			sources := f.conversation(session).Sources
			question, answer := f.answer(session, "As I said, Monday", steady)
			f.must(f.publish(retried, lease, secondWords))
			if err := f.db.SaveChatTurn(f.ctx, sources, question, answer); !errors.Is(err, ErrChatSourceChanged) {
				t.Fatalf("answer built on replaced history returned %v", err)
			}
		})
		t.Run("a cited recording counts after it leaves the collection", func(t *testing.T) {
			f := *f
			f.t = t
			kept, removed := f.recording(), f.recording()
			session := f.collection(kept, removed)
			f.ask(session, "Monday", removed)
			f.exec(`DELETE FROM collection_items WHERE collection_id=$1 AND item_id=$2`, session.ItemID, removed)
			f.replace(removed, secondWords)
			f.expect(session, "", "Q: Monday|Monday")
		})
		t.Run("a recording added later does not touch earlier answers", func(t *testing.T) {
			f := *f
			f.t = t
			first, later := f.recording(), f.recording()
			session := f.collection(first)
			f.ask(session, "Monday", first)
			f.exec(`INSERT INTO collection_items(collection_id,item_type,item_id,added_at) VALUES($1,'audio',$2,clock_timestamp())`, session.ItemID, later)
			f.replace(later, secondWords)
			f.expect(session, "Q: Monday|Monday", "")
		})
		t.Run("a transcript from before revisions counts as the first", func(t *testing.T) {
			f := *f
			f.t = t
			legacy, other := f.recording(), f.recording()
			f.exec(`UPDATE audio_transcriptions SET source_revision=0 WHERE id=$1`, legacy)
			session := f.collection(legacy, other)
			f.ask(session, "Ana", other)
			f.expect(session, "Q: Ana|Ana", "")
			f.replace(legacy, secondWords)
			if revision := f.audio(legacy).SourceRevision; revision != 2 {
				t.Fatalf("replaced legacy transcript has revision %d, want 2", revision)
			}
			f.expect(session, "", "Q: Ana|Ana")
		})
		t.Run("a deleted recording refuses the answer", func(t *testing.T) {
			f := *f
			f.t = t
			id := f.recording()
			session := f.collection(id)
			sources := f.conversation(session).Sources
			question, answer := f.answer(session, "Monday", id)
			f.must(f.db.DeleteAudioTranscriptionForActor(f.ctx, id, &f.user, nil))
			if err := f.db.SaveChatTurn(f.ctx, sources, question, answer); !errors.Is(err, ErrChatSourceChanged) {
				t.Fatalf("answer about a deleted recording returned %v", err)
			}
		})
		t.Run("a replacement without passages", func(t *testing.T) {
			f := *f
			f.t = t
			id, other := f.recording(), f.recording()
			item, both := f.session("audio", id), f.collection(id, other)
			f.ask(item, "Monday", id)
			f.ask(both, "Ana", other)
			f.replace(id, secondWords)
			tx, err := f.db.BeginTxx(f.ctx, nil)
			f.must(err)
			defer tx.Rollback()
			f.must(replaceMediaSegmentsTx(f.ctx, tx, "audio", id, nil))
			f.must(tx.Commit())
			f.expect(item, "", "Q: Monday|Monday")
			f.expect(both, "", "Q: Ana|Ana")

			// A new answer about another recording is current, and stays so
			// when the passages are filled in later.
			f.ask(both, "Ana again", other)
			f.expect(both, "Q: Ana again|Ana again", "Q: Ana|Ana")
			f.must(f.db.EnsureLegacyMediaSegments(f.ctx, "audio", id, secondWords, []models.MediaSegment{{Text: secondWords}}, nil))
			f.expect(both, "Q: Ana again|Ana again", "Q: Ana|Ana")
		})
		t.Run("an uncited recording counts after it leaves the collection", func(t *testing.T) {
			f := *f
			f.t = t
			kept, removed := f.recording(), f.recording()
			session := f.collection(kept, removed)
			f.ask(session, "Ana", kept)
			f.exec(`DELETE FROM collection_items WHERE collection_id=$1 AND item_id=$2`, session.ItemID, removed)
			f.replace(removed, secondWords)
			f.expect(session, "", "Q: Ana|Ana")
		})
	})
}

// replacePassages is what is left of a replacement published before revisions
// were tracked: new passages, and a revision that says nothing.
func (f *fenceFixture) replacePassages(id, words string) {
	f.t.Helper()
	tx, err := f.db.BeginTxx(f.ctx, nil)
	f.must(err)
	defer tx.Rollback()
	f.must(replaceMediaSegmentsTx(f.ctx, tx, "audio", id, []models.MediaSegment{{Text: words}}))
	f.must(tx.Commit())
}

func (f *fenceFixture) leave(session *models.TranscriptChatSession, audioID string) {
	f.t.Helper()
	f.exec(`DELETE FROM collection_items WHERE collection_id=$1 AND item_id=$2`, session.ItemID, audioID)
}

func (f *fenceFixture) join(session *models.TranscriptChatSession, audioID string) {
	f.t.Helper()
	f.exec(`INSERT INTO collection_items(collection_id,item_type,item_id,added_at) VALUES($1,'audio',$2,clock_timestamp())`, session.ItemID, audioID)
}

// A replacement sets an answer aside. Deleting the recording afterwards takes
// its revision with it, and must not bring the answer back (#151).
func TestDeletingARecordingDoesNotRestoreItsAnswers(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		for _, c := range []struct {
			name          string
			leaves, cites bool
		}{
			{name: "recorded", cites: true},
			{name: "recorded without a citation"},
			{name: "recorded, then left the collection", leaves: true},
		} {
			f.t.Run(c.name, func(t *testing.T) {
				f := *f
				f.t = t
				doomed, other := f.recording(), f.recording()
				session := f.collection(doomed, other)
				cite := other
				if c.cites {
					cite = doomed
				}
				f.ask(session, "Monday", cite)
				f.expect(session, "Q: Monday|Monday", "")
				f.replace(doomed, secondWords)
				f.expect(session, "", "Q: Monday|Monday")
				if c.leaves {
					f.leave(session, doomed)
				}
				f.must(f.db.DeleteAudioTranscriptionForActor(f.ctx, doomed, &f.user, nil))
				f.expect(session, "", "Q: Monday|Monday")

				// The collection still works, and the deletion is settled.
				f.ask(session, "Ana", other)
				f.expect(session, "Q: Ana|Ana", "Q: Monday|Monday")
			})
		}
		f.t.Run("answers that never covered it", func(t *testing.T) {
			f := *f
			f.t = t
			first, doomed := f.recording(), f.recording()
			session := f.collection(first)
			f.ask(session, "Ana", first)
			f.join(session, doomed)
			f.must(f.db.DeleteAudioTranscriptionForActor(f.ctx, doomed, &f.user, nil))
			f.expect(session, "Q: Ana|Ana", "")
		})
	})
}

// Nothing proves which transcripts a collection answer without a record used.
// Every attempt to work it out from citations, membership or times has missed
// a case, so it is out of date whatever happened or did not happen (#151).
func TestUnrecordedCollectionAnswerIsAlwaysOutOfDate(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		for _, c := range []struct {
			name string
			// The answer used both recordings. It cites these.
			cites func(used, other string) []string
			then  func(f *fenceFixture, session *models.TranscriptChatSession, used string)
		}{
			{name: "no change at all"},
			{name: "no change, without a citation", cites: func(_, _ string) []string { return nil }},
			{name: "a recording it does not cite was replaced, then left",
				cites: func(_, other string) []string { return []string{other} },
				then: func(f *fenceFixture, session *models.TranscriptChatSession, used string) {
					f.replace(used, secondWords)
					f.expect(session, "", "Q: Monday|Monday")
					f.leave(session, used)
				}},
			{name: "a recording left and came back",
				cites: func(_, other string) []string { return []string{other} },
				then: func(f *fenceFixture, session *models.TranscriptChatSession, used string) {
					f.leave(session, used)
					f.expect(session, "", "Q: Monday|Monday")
					f.join(session, used)
				}},
			{name: "replaced while away, then came back",
				cites: func(_, other string) []string { return []string{other} },
				then: func(f *fenceFixture, session *models.TranscriptChatSession, used string) {
					f.leave(session, used)
					f.replace(used, secondWords)
					f.join(session, used)
				}},
			{name: "replaced before revisions were tracked",
				cites: func(_, other string) []string { return []string{other} },
				then: func(f *fenceFixture, _ *models.TranscriptChatSession, used string) {
					f.exec(`UPDATE audio_transcriptions SET source_revision=0 WHERE id=$1`, used)
					f.replacePassages(used, secondWords)
				}},
			{name: "every recording left",
				then: func(f *fenceFixture, session *models.TranscriptChatSession, _ string) {
					f.exec(`DELETE FROM collection_items WHERE collection_id=$1`, session.ItemID)
				}},
		} {
			f.t.Run(c.name, func(t *testing.T) {
				f := *f
				f.t = t
				used, other := f.recording(), f.recording()
				session := f.collection(used, other)
				cite := []string{used, other}
				if c.cites != nil {
					cite = c.cites(used, other)
				}
				f.saveUnrecorded(f.answer(session, "Monday", cite...))
				if c.then != nil {
					c.then(&f, session, used)
				}
				f.expect(session, "", "Q: Monday|Monday")
				for _, message := range f.conversation(session).Superseded {
					if !message.SourceUntracked {
						t.Errorf("%s message does not say that its sources are unknown", message.Role)
					}
				}

				// Asking again gives an answer that can be tracked.
				f.join(session, f.recording())
				f.ask(session, "Ana", other)
				f.expect(session, "Q: Ana|Ana", "Q: Monday|Monday")
			})
		}
		f.t.Run("saved by an old instance beside recorded answers", func(t *testing.T) {
			// A rolling deploy: both versions write to one conversation, and
			// no transcript changes. Only the answer with a record is trusted,
			// and the old one neither borrows that record nor harms it.
			f := *f
			f.t = t
			left, kept := f.recording(), f.recording()
			session := f.collection(left, kept)
			f.ask(session, "Ana", kept)
			f.saveUnrecorded(f.answer(session, "Old instance", left))
			f.ask(session, "Friday", kept)
			f.expect(session, "Q: Ana|Ana|Q: Friday|Friday", "Q: Old instance|Old instance")
			for _, message := range f.conversation(session).Current {
				if message.SourceUntracked {
					t.Errorf("recorded %s message is marked as untracked", message.Role)
				}
			}

			f.replace(left, secondWords)
			f.expect(session, "", "Q: Ana|Ana|Q: Old instance|Old instance|Q: Friday|Friday")
			for _, message := range f.conversation(session).Superseded {
				if old := strings.HasSuffix(message.Content, "Old instance"); message.SourceUntracked != old {
					t.Errorf("%q: untracked = %t, want %t", message.Content, message.SourceUntracked, old)
				}
			}
		})
		f.t.Run("does not hold on to a recording that left", func(t *testing.T) {
			f := *f
			f.t = t
			left, kept := f.recording(), f.recording()
			session := f.collection(left, kept)
			f.saveUnrecorded(f.answer(session, "Monday", left))
			f.leave(session, left)
			if sources := f.conversation(session).Sources; len(sources) != 1 || sources[kept] != 1 {
				t.Fatalf("sources = %v, want only the recording still in the collection", sources)
			}
		})
	})
}

// A recording that left the collection matters only while an answer about it
// is still part of the conversation.
func TestRecordingThatLeftStopsCountingOnceItsAnswersAreSetAside(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		for _, first := range []string{"cited", "not cited"} {
			removed, kept := f.recording(), f.recording()
			session := f.collection(removed, kept)
			if first == "cited" {
				f.ask(session, "Monday", removed)
			} else {
				f.ask(session, "Monday", kept)
			}
			f.leave(session, removed)

			// The model still sees the first answer, so the second rests on it.
			f.ask(session, "As I said, Monday", kept)
			f.replace(removed, secondWords)
			f.expect(session, "", "Q: Monday|Monday|Q: As I said, Monday|As I said, Monday")

			if sources := f.conversation(session).Sources; len(sources) != 1 || sources[kept] != 1 {
				f.t.Fatalf("sources = %v, want only the recording still in the collection", sources)
			}
			f.ask(session, "Ana", kept)
			f.replace(removed, firstWords)
			f.expect(session, "Q: Ana|Ana", "Q: Monday|Monday|Q: As I said, Monday|As I said, Monday")
		}
	})
}

// An answer that used only PDFs or videos says so, instead of looking like one
// from before sources were recorded.
func TestAnswerWithoutRecordingsIsNotBlamedOnOne(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		pending := f.pendingRecording()
		session := f.collection(pending)
		question, answer := f.answer(session, "From the PDF")
		f.must(f.db.SaveChatTurn(f.ctx, f.conversation(session).Sources, question, answer))

		var stored json.RawMessage
		f.must(f.db.GetContext(f.ctx, &stored, `SELECT citations FROM transcript_chat_messages WHERE id=$1`, question.ID))
		var records []map[string]string
		f.must(json.Unmarshal(stored, &records))
		if len(records) != 1 || records[0]["answer_id"] != answer.ID || records[0]["item_id"] != "" {
			f.t.Fatalf("stored record = %s", stored)
		}
		// A server from before this change reads the same column as citations.
		var old []models.Citation
		f.must(json.Unmarshal(stored, &old))
		for _, message := range append(f.conversation(session).Current, *question) {
			if string(message.Citations) != "[]" {
				f.t.Errorf("%s message exposes %s", message.Role, message.Citations)
			}
		}

		f.must(f.publish(pending, f.claimTranscription(pending), firstWords))
		f.expect(session, "Q: From the PDF|From the PDF", "")
		f.replace(pending, secondWords)
		f.expect(session, "Q: From the PDF|From the PDF", "")
	})
}

// The record sits with the question. When the limit falls between the two,
// the answer alone cannot be judged, so it is left out.
func TestHistoryLimitDoesNotSplitATurn(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		kept, removed := f.recording(), f.recording()
		load := func(session *models.TranscriptChatSession, limit int) string {
			conversation, err := f.db.LoadChatConversation(f.ctx, session, limit, nil)
			f.must(err)
			var out []string
			for _, message := range append(conversation.Current, conversation.Superseded...) {
				out = append(out, message.Content)
			}
			return strings.Join(out, "|")
		}
		session := f.collection(kept, removed)
		f.ask(session, "Monday", kept)
		f.leave(session, removed)
		// Without its record the first answer would look like an untracked one.
		f.replace(removed, secondWords)
		f.ask(session, "Ana", kept)
		for limit, want := range map[int]string{
			1: "", 2: "Q: Ana|Ana", 3: "Q: Ana|Ana", 4: "Q: Ana|Ana|Q: Monday|Monday",
		} {
			if got := load(session, limit); got != want {
				f.t.Errorf("limit %d returns %q, want %q", limit, got, want)
			}
		}

		// A limit out of range means 50, and the same rule holds there.
		long := f.collection(kept)
		f.ask(long, "Monday", kept)
		f.exec(`INSERT INTO transcript_chat_messages(session_id,role,content,created_at)
			SELECT $1,'user','later',clock_timestamp()+n*INTERVAL '1 millisecond' FROM generate_series(1,49) n`, long.ID)
		for _, limit := range []int{0, -1, 201, 50} {
			if got := load(long, limit); strings.Contains(got, "Monday") || strings.Count(got, "later") != 49 {
				f.t.Errorf("limit %d returns an answer without its question: %q", limit, got)
			}
			if listed, err := f.db.ListChatMessages(f.ctx, long.ID, limit); err != nil || len(listed) != 50 {
				f.t.Errorf("limit %d lists %d messages, want 50: %v", limit, len(listed), err)
			}
		}
	})
}

func TestNormalizeChatMessageLimit(t *testing.T) {
	for limit, want := range map[int]int{-1: 50, 0: 50, 1: 1, 50: 50, 200: 200, 201: 50} {
		if got := normalizeChatMessageLimit(limit); got != want {
			t.Errorf("limit %d becomes %d, want %d", limit, got, want)
		}
	}
}
