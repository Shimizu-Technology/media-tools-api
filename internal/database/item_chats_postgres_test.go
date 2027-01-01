package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// The rule under test (#191): a conversation never outlives the recording or
// PDF it is about, and nothing can bring it back.

func (f *fenceFixture) in(t *testing.T) *fenceFixture {
	sub := *f
	sub.t = t
	return &sub
}

// item creates a published item that belongs to the user, the key, or both.
func (f *fenceFixture) item(kind string, userID, keyID *string) string {
	f.t.Helper()
	if kind == "audio" {
		id := f.recording()
		f.exec(`UPDATE audio_transcriptions SET user_id=$2, api_key_id=$3 WHERE id=$1`, id, userID, keyID)
		return id
	}
	page := 1
	pdf := &models.PDFExtraction{Filename: uuid.NewString(), OriginalName: "Plan.pdf", PageCount: 1,
		TextContent: firstWords, WordCount: 8, Status: "completed", UserID: userID, APIKeyID: keyID}
	f.must(f.db.CreatePDFExtractionWithSegments(f.ctx, pdf, []models.MediaSegment{{PageNumber: &page, Text: firstWords}}))
	cleanupLeaseFixture(f.t, f.db, `DELETE FROM pdf_extractions WHERE id=$1`, pdf.ID)
	return pdf.ID
}

func (f *fenceFixture) key() string {
	f.t.Helper()
	id := uuid.NewString()
	f.exec(`INSERT INTO api_keys(id,key_hash,key_prefix,name,user_id) VALUES($1,$2,'test','Item chat fixture',$3)`, id, uuid.NewString(), f.user)
	cleanupLeaseFixture(f.t, f.db, `DELETE FROM api_keys WHERE id=$1`, id)
	cleanupLeaseFixture(f.t, f.db, `DELETE FROM transcript_chat_sessions WHERE api_key_id=$1`, id)
	return id
}

func (f *fenceFixture) chat(kind, itemID string, userID, keyID *string) *models.TranscriptChatSession {
	f.t.Helper()
	session, err := f.db.GetOrCreateChatSession(f.ctx, kind, itemID, userID, keyID)
	f.must(err)
	cleanupLeaseFixture(f.t, f.db, `DELETE FROM transcript_chat_sessions WHERE id=$1`, session.ID)
	f.ask(session, "Monday")
	return session
}

func (f *fenceFixture) delete(ctx context.Context, kind, id string, userID, keyID *string) error {
	if kind == "audio" {
		return f.db.DeleteAudioTranscriptionForActor(ctx, id, userID, keyID)
	}
	return f.db.DeletePDFExtractionForActor(ctx, id, userID, keyID)
}

// rows counts what is left of an item and of these conversations.
func (f *fenceFixture) rows(kind, id string, sessions ...*models.TranscriptChatSession) (items, chats, messages int) {
	f.t.Helper()
	f.must(f.db.GetContext(f.ctx, &items, `SELECT count(*) FROM `+chatItemTables[kind]+` WHERE id=$1`, id))
	f.must(f.db.GetContext(f.ctx, &chats, `SELECT count(*) FROM transcript_chat_sessions WHERE item_type=$1 AND item_id=$2`, kind, id))
	for _, session := range sessions {
		var count int
		f.must(f.db.GetContext(f.ctx, &count, `SELECT count(*) FROM transcript_chat_messages WHERE session_id=$1`, session.ID))
		messages += count
	}
	return items, chats, messages
}

func (f *fenceFixture) expectRows(kind, id string, want [3]int, sessions ...*models.TranscriptChatSession) {
	f.t.Helper()
	items, chats, messages := f.rows(kind, id, sessions...)
	if got := [3]int{items, chats, messages}; got != want {
		f.t.Fatalf("%s has %v items, conversations and messages, want %v", kind, got, want)
	}
}

func forEachChatItem(t *testing.T, run func(f *fenceFixture, kind string)) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		for _, kind := range []string{"audio", "pdf"} {
			f.t.Run(kind, func(t *testing.T) { run(f.in(t), kind) })
		}
	})
}

func TestDeletingAnItemRemovesItsConversations(t *testing.T) {
	forEachChatItem(t, func(f *fenceFixture, kind string) {
		key, strangerKey := f.key(), f.key()
		stranger := createPasswordTestUser(f.t, f.db)
		for _, owner := range []struct {
			name      string
			user, key *string
		}{{"user", &f.user, nil}, {"API key", nil, &key}} {
			f.t.Run(owner.name, func(t *testing.T) {
				f := f.in(t)
				id, neighbor := f.item(kind, owner.user, owner.key), f.item(kind, owner.user, owner.key)
				session, kept := f.chat(kind, id, owner.user, owner.key), f.chat(kind, neighbor, owner.user, owner.key)

				if f.delete(f.ctx, kind, id, &stranger, nil) == nil || f.delete(f.ctx, kind, id, nil, &strangerKey) == nil {
					t.Fatal("someone else could delete the item")
				}
				f.expectRows(kind, id, [3]int{1, 1, 2}, session)

				f.must(f.delete(f.ctx, kind, id, owner.user, owner.key))
				f.expectRows(kind, id, [3]int{0, 0, 0}, session)
				f.expectRows(kind, neighbor, [3]int{1, 1, 2}, kept)

				quiet := f.item(kind, owner.user, owner.key)
				f.must(f.delete(f.ctx, kind, quiet, owner.user, owner.key))
				f.expectRows(kind, quiet, [3]int{0, 0, 0})
			})
		}
		// The browser and an API key keep separate conversations about one item.
		f.t.Run("every conversation about it", func(t *testing.T) {
			f := f.in(t)
			id := f.item(kind, &f.user, &key)
			byUser, byKey := f.chat(kind, id, &f.user, nil), f.chat(kind, id, nil, &key)
			f.expectRows(kind, id, [3]int{1, 2, 4}, byUser, byKey)
			f.must(f.delete(f.ctx, kind, id, &f.user, nil))
			f.expectRows(kind, id, [3]int{0, 0, 0}, byUser, byKey)
		})
	})
}

func TestDeletingARecordingWithoutAnActorRemovesItsConversations(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		id := f.item("audio", &f.user, nil)
		session := f.chat("audio", id, &f.user, nil)
		f.must(f.db.DeleteAudioTranscription(f.ctx, id))
		f.expectRows("audio", id, [3]int{0, 0, 0}, session)
	})
}

// A replacement keeps the conversation (#194). Deleting the recording does not.
func TestDeletingAReplacedRecordingRemovesItsConversation(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		id := f.item("audio", &f.user, nil)
		session := f.chat("audio", id, &f.user, nil)
		f.replace(id, secondWords)
		f.expect(session, "", "Q: Monday|Monday")
		f.ask(session, "Friday", id)
		f.expectRows("audio", id, [3]int{1, 1, 4}, session)
		f.must(f.delete(f.ctx, "audio", id, &f.user, nil))
		f.expectRows("audio", id, [3]int{0, 0, 0}, session)
	})
}

// gate blocks other sessions with one statement until it is released.
func (f *fenceFixture) gate(query string, args ...any) (release func()) {
	f.t.Helper()
	tx, err := f.db.BeginTxx(f.ctx, nil)
	f.must(err)
	f.t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(f.ctx, query, args...)
	f.must(err)
	return func() { f.t.Helper(); f.must(tx.Rollback()) }
}

const holdConversation = `SELECT id FROM transcript_chat_sessions WHERE id=$1 FOR NO KEY UPDATE`

// A delete that fails on the conversation must keep the item as well.
func TestItemAndConversationAreDeletedTogether(t *testing.T) {
	forEachChatItem(t, func(f *fenceFixture, kind string) {
		id := f.item(kind, &f.user, nil)
		session := f.chat(kind, id, &f.user, nil)
		release := f.gate(holdConversation, session.ID)
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		deleted := make(chan error, 1)
		go func() { deleted <- f.delete(ctx, kind, id, &f.user, nil) }()
		f.waitForWaiters(1)
		cancel()
		if err := <-deleted; err == nil {
			f.t.Fatal("the delete did not wait for the conversation")
		}
		release()
		f.expectRows(kind, id, [3]int{1, 1, 2}, session)
	})
}

// refusedAfterDelete says a late answer was turned down for the right reason.
func refusedAfterDelete(err error) bool {
	return errors.Is(err, ErrChatSourceChanged) || errors.Is(err, ErrChatItemDeleted)
}

func TestAnswerRacingADeleteSavesNothing(t *testing.T) {
	forEachChatItem(t, func(f *fenceFixture, kind string) {
		start := func(f *fenceFixture) (string, *models.TranscriptChatSession, func() error) {
			id := f.item(kind, &f.user, nil)
			session := f.chat(kind, id, &f.user, nil)
			sources := f.conversation(session).Sources
			question, answer := f.answer(session, "Late")
			return id, session, func() error { return f.db.SaveChatTurn(f.ctx, sources, question, answer) }
		}
		f.t.Run("delete first", func(t *testing.T) {
			f := f.in(t)
			id, session, save := start(f)
			f.must(f.delete(f.ctx, kind, id, &f.user, nil))
			if err := save(); !refusedAfterDelete(err) {
				t.Fatalf("late answer returned %v", err)
			}
			if _, err := f.db.GetOrCreateChatSession(f.ctx, kind, id, &f.user, nil); !errors.Is(err, ErrChatItemDeleted) {
				t.Fatalf("opening the conversation again returned %v", err)
			}
			f.expectRows(kind, id, [3]int{0, 0, 0}, session)
		})
		f.t.Run("answer arrives while the delete commits", func(t *testing.T) {
			f := f.in(t)
			id, session, save := start(f)
			release := f.gate(holdConversation, session.ID)
			deleted, saved := make(chan error, 1), make(chan error, 1)
			go func() { deleted <- f.delete(f.ctx, kind, id, &f.user, nil) }()
			f.waitForWaiters(1) // It has the item and waits for the conversation.
			go func() { saved <- save() }()
			time.Sleep(30 * time.Millisecond)
			release()
			f.must(<-deleted)
			// The answer may still win the conversation. It is gone either way.
			if err := <-saved; err != nil && !refusedAfterDelete(err) {
				t.Fatalf("late answer returned %v", err)
			}
			f.expectRows(kind, id, [3]int{0, 0, 0}, session)
		})
		f.t.Run("delete arrives while the answer commits", func(t *testing.T) {
			f := f.in(t)
			id, session, save := start(f)
			release := f.gate(`LOCK TABLE transcript_chat_messages IN SHARE MODE`)
			deleted, saved := make(chan error, 1), make(chan error, 1)
			go func() { saved <- save() }()
			f.waitForWaiters(1) // It has the conversation and is writing.
			go func() { deleted <- f.delete(f.ctx, kind, id, &f.user, nil) }()
			f.waitForWaiters(2)
			release()
			f.must(<-saved)
			f.must(<-deleted)
			f.expectRows(kind, id, [3]int{0, 0, 0}, session)
		})
		// An older server deletes the item and leaves the conversation.
		f.t.Run("conversation left behind", func(t *testing.T) {
			f := f.in(t)
			id, session, save := start(f)
			f.exec(`DELETE FROM `+chatItemTables[kind]+` WHERE id=$1`, id)
			if err := save(); !refusedAfterDelete(err) {
				t.Fatalf("late answer returned %v", err)
			}
			f.expectRows(kind, id, [3]int{0, 1, 2}, session)
		})
	})
}

// Reading a chat opens a conversation, so it can race a delete as well.
func TestOpeningAConversationRacingADelete(t *testing.T) {
	forEachChatItem(t, func(f *fenceFixture, kind string) {
		key := f.key()
		f.t.Run("delete first", func(t *testing.T) {
			f := f.in(t)
			id := f.item(kind, &f.user, &key)
			release := f.gate(holdConversation, f.chat(kind, id, &f.user, nil).ID)
			deleted, opened := make(chan error, 1), make(chan error, 1)
			go func() { deleted <- f.delete(f.ctx, kind, id, &f.user, nil) }()
			f.waitForWaiters(1)
			go func() {
				_, err := f.db.GetOrCreateChatSession(f.ctx, kind, id, nil, &key)
				opened <- err
			}()
			f.waitForWaiters(2)
			release()
			f.must(<-deleted)
			if err := <-opened; !errors.Is(err, ErrChatItemDeleted) {
				t.Fatalf("opening a conversation returned %v", err)
			}
			f.expectRows(kind, id, [3]int{0, 0, 0})
		})
		f.t.Run("conversation first", func(t *testing.T) {
			f := f.in(t)
			id := f.item(kind, &f.user, nil)
			release := f.gate(`LOCK TABLE transcript_chat_sessions IN SHARE MODE`)
			deleted, opened := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := f.db.GetOrCreateChatSession(f.ctx, kind, id, &f.user, nil)
				opened <- err
			}()
			f.waitForWaiters(1)
			go func() { deleted <- f.delete(f.ctx, kind, id, &f.user, nil) }()
			f.waitForWaiters(2)
			release()
			f.must(<-opened)
			f.must(<-deleted)
			f.expectRows(kind, id, [3]int{0, 0, 0})
		})
	})
}

// Account deletion locks the account, then conversations, then items. Neither
// a delete nor a new conversation may hold the item while it waits for it.
func TestItemChatsDoNotDeadlockWithAccountDeletion(t *testing.T) {
	forEachChatItem(t, func(f *fenceFixture, kind string) {
		key := f.key()
		for _, owner := range []struct {
			name, lock string
			lockID     string
			user, key  *string
		}{
			{"user", `SELECT id FROM users WHERE id=$1 FOR UPDATE`, f.user, &f.user, nil},
			{"API key", `SELECT id FROM api_keys WHERE id=$1 FOR UPDATE`, key, nil, &key},
		} {
			for _, action := range []string{"delete", "open"} {
				f.t.Run(owner.name+" "+action, func(t *testing.T) {
					f := f.in(t)
					id := f.item(kind, owner.user, owner.key)
					if action == "delete" {
						f.chat(kind, id, owner.user, owner.key)
					}
					tx, err := f.db.BeginTxx(f.ctx, nil)
					f.must(err)
					defer tx.Rollback()
					_, err = tx.ExecContext(f.ctx, owner.lock, owner.lockID)
					f.must(err)
					_, err = tx.ExecContext(f.ctx, `DELETE FROM transcript_chat_sessions WHERE item_type=$1 AND item_id=$2`, kind, id)
					f.must(err)
					done := make(chan error, 1)
					go func() {
						if action == "delete" {
							done <- f.delete(f.ctx, kind, id, owner.user, owner.key)
							return
						}
						_, err := f.db.GetOrCreateChatSession(f.ctx, kind, id, owner.user, owner.key)
						done <- err
					}()
					f.waitForWaiters(1)
					if _, err := tx.ExecContext(f.ctx, `SELECT id FROM `+chatItemTables[kind]+` WHERE id=$1 FOR UPDATE NOWAIT`, id); err != nil {
						t.Fatalf("account deletion would wait for the item: %v", err)
					}
					f.must(tx.Rollback())
					f.must(<-done)
				})
			}
		}
	})
}

// A collection's conversation is not about one item, so it stays. Answers that
// cite a deleted PDF or video are no longer current.
func TestCollectionAnswersCitingADeletedItemAreSetAside(t *testing.T) {
	forEachFenceProtocol(t, func(f *fenceFixture) {
		cite := func(f *fenceFixture, session *models.TranscriptChatSession, text, kind, id string) func() {
			sources := f.conversation(session).Sources
			question, answer := f.answer(session, text)
			segments, err := f.db.ListMediaSegments(f.ctx, kind, id)
			f.must(err)
			answer.Citations, err = json.Marshal([]models.Citation{{SegmentID: segments[0].ID, ItemType: kind, ItemID: id}})
			f.must(err)
			return func() { f.t.Helper(); f.must(f.db.SaveChatTurn(f.ctx, sources, question, answer)) }
		}
		f.t.Run("PDF", func(t *testing.T) {
			f := f.in(t)
			audio, doomed, kept := f.recording(), f.item("pdf", &f.user, nil), f.item("pdf", &f.user, nil)
			session := f.collection(audio)
			f.exec(`INSERT INTO collection_items(collection_id,item_type,item_id) VALUES($1,'pdf',$2),($1,'pdf',$3)`, session.ItemID, doomed, kept)
			cite(f, session, "Doomed", "pdf", doomed)()
			cite(f, session, "Kept", "pdf", kept)()
			f.ask(session, "Ana", audio)
			f.expect(session, "Q: Doomed|Doomed|Q: Kept|Kept|Q: Ana|Ana", "")
			late := cite(f, session, "Late", "pdf", doomed)

			f.must(f.delete(f.ctx, "pdf", doomed, &f.user, nil))
			f.expect(session, "Q: Kept|Kept|Q: Ana|Ana", "Q: Doomed|Doomed")
			late()
			f.expect(session, "Q: Kept|Kept|Q: Ana|Ana", "Q: Doomed|Doomed|Q: Late|Late")
			f.ask(session, "Again", audio)
			f.expect(session, "Q: Kept|Kept|Q: Ana|Ana|Q: Again|Again", "Q: Doomed|Doomed|Q: Late|Late")
		})
		// An answer is matched to its question by ID, whatever their order.
		f.t.Run("answer that sorts before its question", func(t *testing.T) {
			f := f.in(t)
			doomed := f.item("pdf", &f.user, nil)
			session := f.collection()
			cite(f, session, "Doomed", "pdf", doomed)()
			f.exec(`UPDATE transcript_chat_messages SET created_at=created_at - INTERVAL '1 second' WHERE session_id=$1 AND role='assistant'`, session.ID)
			f.expect(session, "Doomed|Q: Doomed", "")
			f.must(f.delete(f.ctx, "pdf", doomed, &f.user, nil))
			f.expect(session, "", "Doomed|Q: Doomed")
		})
		f.t.Run("video", func(t *testing.T) {
			f := f.in(t)
			doomed, _ := insertTestTranscriptWithJob(t, f.db)
			f.exec(`UPDATE transcripts SET user_id=$2 WHERE id=$1`, doomed, f.user)
			session := f.collection()
			f.exec(`INSERT INTO collection_items(collection_id,item_type,item_id) VALUES($1,'transcript',$2)`, session.ItemID, doomed)
			question, answer := f.answer(session, "Video")
			answer.Citations = json.RawMessage(`[{"segment_id":"` + uuid.NewString() + `","item_type":"transcript","item_id":"` + doomed + `"}]`)
			f.must(f.db.SaveChatTurn(f.ctx, ChatSources{}, question, answer))
			f.expect(session, "Q: Video|Video", "")
			f.must(f.db.DeleteTranscriptForActor(f.ctx, doomed, &f.user, nil))
			f.expect(session, "", "Q: Video|Video")
		})
		f.t.Run("recording", func(t *testing.T) {
			f := f.in(t)
			doomed, other := f.recording(), f.recording()
			session, own := f.collection(doomed, other), f.chat("audio", doomed, &f.user, nil)
			f.ask(session, "Monday", doomed)
			f.must(f.delete(f.ctx, "audio", doomed, &f.user, nil))
			f.expect(session, "", "Q: Monday|Monday")
			f.expectRows("audio", doomed, [3]int{0, 0, 0}, own)
		})
	})
}

// The operator runs this SQL from the document, so the test does too.
func TestOrphanedItemChatCleanup(t *testing.T) {
	document, err := os.ReadFile(filepath.Join("..", "..", "docs", "ORPHANED_ITEM_CHATS.md"))
	if err != nil {
		t.Fatal(err)
	}
	block := func(name string) string {
		_, rest, _ := strings.Cut(string(document), "<!-- "+name+":")
		_, rest, _ = strings.Cut(rest, "```sql\n")
		query, _, found := strings.Cut(rest, "```")
		if !found {
			t.Fatalf("%s not found in the document", name)
		}
		return strings.TrimSuffix(strings.TrimSpace(query), ";")
	}
	count, cleanup := block("orphan-count"), block("orphan-cleanup")

	forEachFenceProtocol(t, func(f *fenceFixture) {
		type tally struct {
			Kind          string `db:"item_type"`
			Conversations int    `db:"conversations"`
			Messages      int    `db:"messages"`
		}
		tallies := func(q sqlx.QueryerContext) map[string]tally {
			f.t.Helper()
			var rows []tally
			f.must(sqlx.SelectContext(f.ctx, q, &rows, count))
			out := map[string]tally{}
			for _, row := range rows {
				out[row.Kind] = row
			}
			return out
		}
		before := tallies(f.db)
		var kept, orphans []*models.TranscriptChatSession
		for _, kind := range []string{"audio", "pdf"} {
			kept = append(kept, f.chat(kind, f.item(kind, &f.user, nil), &f.user, nil))
			doomed := f.item(kind, &f.user, nil)
			orphans = append(orphans, f.chat(kind, doomed, &f.user, nil))
			// This is how every delete worked before this release.
			f.exec(`DELETE FROM `+chatItemTables[kind]+` WHERE id=$1`, doomed)
		}
		collection := f.collection(f.recording())
		f.ask(collection, "Ana")
		kept = append(kept, collection)

		readOnly, err := f.db.BeginTxx(f.ctx, &sql.TxOptions{ReadOnly: true})
		f.must(err)
		defer readOnly.Rollback()
		found := tallies(readOnly)
		f.must(readOnly.Rollback())
		total := 0
		for _, kind := range []string{"audio", "pdf"} {
			if found[kind].Conversations != before[kind].Conversations+1 || found[kind].Messages != before[kind].Messages+2 {
				f.t.Fatalf("%s count went from %+v to %+v", kind, before[kind], found[kind])
			}
			total += found[kind].Conversations
		}

		// It covers every conversation in the database, so never commit it.
		tx, err := f.db.BeginTxx(f.ctx, nil)
		f.must(err)
		defer tx.Rollback()
		result, err := tx.ExecContext(f.ctx, cleanup)
		f.must(err)
		if removed, err := result.RowsAffected(); err != nil || int(removed) != total {
			f.t.Fatalf("cleanup removed %d conversations, counted %d: %v", removed, total, err)
		}
		if left := tallies(tx); len(left) != 0 {
			f.t.Fatalf("still orphaned after the cleanup: %v", left)
		}
		for want, sessions := range map[int][]*models.TranscriptChatSession{2: kept, 0: orphans} {
			for _, session := range sessions {
				var messages int
				f.must(tx.GetContext(f.ctx, &messages, `SELECT count(*) FROM transcript_chat_messages WHERE session_id=$1`, session.ID))
				if messages != want {
					f.t.Errorf("%s conversation keeps %d messages, want %d", session.ItemType, messages, want)
				}
			}
		}
	})
}
