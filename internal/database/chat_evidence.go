package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// ErrSourceSuperseded means a newer transcript was published after a summary,
// title or layout read its source. The result describes words that are no
// longer current, so it must not be saved.
var ErrSourceSuperseded = errors.New("a newer transcript replaced the source of this result")

// ErrChatSourceChanged is the same refusal for an answer. It is separate
// because a person is waiting for this one and can simply ask again.
var ErrChatSourceChanged = errors.New("the source changed before the answer was saved")

// requireAudioRevisionTx locks the recording and refuses a result computed
// from an earlier transcript. A publication updates the same row, so holding
// this lock until commit makes the check and the write one atomic step.
//
// Publication also revokes the derivative job's lease, which normally stops a
// late writer first. The revision is the direct statement of the rule, and it
// still holds if some future path replaces a transcript without that step.
func requireAudioRevisionTx(ctx context.Context, tx *sqlx.Tx, audioID string, revision int64) error {
	var current int64
	if err := tx.GetContext(ctx, &current,
		`SELECT source_revision FROM audio_transcriptions WHERE id=$1 FOR NO KEY UPDATE`, audioID); err != nil {
		return fmt.Errorf("check source revision: %w", err)
	}
	if current != revision {
		return ErrSourceSuperseded
	}
	return nil
}

// ChatSources records the transcript revision of every recording that could
// have influenced an answer, keyed by recording ID. Only recordings appear:
// video and PDF text never changes once it is published.
type ChatSources map[string]int64

// ChatConversation separates messages that rest on the current transcripts
// from those that rest on a replaced one. Only Current may be shown as an
// answer about the recording or sent back to the model as context.
type ChatConversation struct {
	Current    []models.TranscriptChatMessage
	Superseded []models.TranscriptChatMessage
	Sources    ChatSources
}

// chatSourceRecord is how a saved turn remembers one of its sources. The
// records live in the citations of the question, which has none of its own.
// A new column would need a migration and would break servers from before this
// change, which read the table with SELECT *. They and their clients ignore a
// question's citations. SegmentID stays empty so the record still decodes as
// a citation there.
type chatSourceRecord struct {
	SegmentID string `json:"segment_id"`
	ItemType  string `json:"item_type"`
	ItemID    string `json:"item_id"`
	// Revision is a pointer to tell a record from an ordinary citation.
	Revision *int64 `json:"source_revision"`
	// AnswerID names the answer these sources vouch for. Position is not
	// enough: an older server can save its own answer in between.
	AnswerID string `json:"answer_id"`
}

func encodeChatSources(sources ChatSources, answerID string) (json.RawMessage, error) {
	records := make([]chatSourceRecord, 0, len(sources))
	for id, revision := range sources {
		records = append(records, chatSourceRecord{ItemType: "audio", ItemID: id, Revision: &revision, AnswerID: answerID})
	}
	return json.Marshal(records)
}

// chatSourceState is one recording as it relates to a conversation.
type chatSourceState struct {
	ID       string `db:"id"`
	Revision int64  `db:"source_revision"`
	HasText  bool   `db:"has_text"`
	// PublishedAt is when the current passages were written.
	PublishedAt *time.Time `db:"published_at"`
	// AddedAt is set while the recording belongs to the collection.
	AddedAt *time.Time `db:"added_at"`
}

// LoadChatConversation reads a conversation and sorts out which answers still
// match the published transcripts. A turn saved by SaveChatTurn carries the
// revisions it was based on, so that is an exact comparison. Answers from a
// server that recorded nothing go through unrecordedAnswerIsStale.
//
// read holds the revisions of anything the caller already took from a
// recording, such as its title. If one has moved, the caller's copy is out of
// date and the result is ErrChatSourceChanged. Pass nil when only reading.
//
// The order of the reads matters. Messages come first, so a replacement that
// lands in between marks them superseded instead of slipping past. Callers
// must read evidence after this returns, so that Sources is never newer than
// the evidence it vouches for.
func (db *DB) LoadChatConversation(ctx context.Context, session *models.TranscriptChatSession, limit int, read ChatSources) (*ChatConversation, error) {
	messages, err := db.ListChatMessages(ctx, session.ID, limit)
	if err != nil {
		return nil, err
	}

	// A question or answer can rest on a recording that has since left the
	// collection, so those are looked up by ID as well. That also makes them
	// part of Sources.
	cited := make([]map[string]bool, len(messages))
	recorded := map[string]ChatSources{} // by message ID
	ids := []string{}
	if session.ItemType == "audio" {
		ids = append(ids, session.ItemID)
	}
	for id := range read {
		ids = append(ids, id)
	}
	for i := range messages {
		cited[i] = map[string]bool{}
		if len(messages[i].Citations) == 0 {
			continue
		}
		var records []chatSourceRecord
		if err := json.Unmarshal(messages[i].Citations, &records); err != nil {
			return nil, fmt.Errorf("read chat citations: %w", err)
		}
		for _, record := range records {
			if record.ItemType != "audio" {
				continue
			}
			ids = append(ids, record.ItemID)
			if record.Revision == nil {
				cited[i][record.ItemID] = true
				continue
			}
			for _, messageID := range []string{messages[i].ID, record.AnswerID} {
				if recorded[messageID] == nil {
					recorded[messageID] = ChatSources{}
				}
				recorded[messageID][record.ItemID] = *record.Revision
			}
		}
		if messages[i].Role == "user" {
			// The records are bookkeeping, not something to show.
			messages[i].Citations = json.RawMessage(`[]`)
		}
	}
	var collectionID *string
	if session.ItemType == "collection" {
		collectionID = &session.ItemID
	}

	var states []chatSourceState
	if collectionID != nil || len(ids) > 0 {
		if err := db.SelectContext(ctx, &states, `
			SELECT a.id, a.source_revision,
				btrim(a.transcript_text, E' \t\n\r') <> '' AS has_text,
				(SELECT MIN(s.created_at) FROM media_segments s
				 WHERE s.item_type = 'audio' AND s.item_id = a.id) AS published_at,
				ci.added_at
			FROM audio_transcriptions a
			LEFT JOIN collection_items ci
				ON ci.collection_id = $1::uuid AND ci.item_type = 'audio' AND ci.item_id = a.id
			WHERE ci.id IS NOT NULL OR a.id = ANY($2::uuid[])`,
			collectionID, pq.Array(ids)); err != nil {
			return nil, fmt.Errorf("load chat sources: %w", err)
		}
	}

	conversation := &ChatConversation{
		Current:    []models.TranscriptChatMessage{},
		Superseded: []models.TranscriptChatMessage{},
		Sources:    ChatSources{},
	}
	revisions := make(ChatSources, len(states))
	for _, state := range states {
		revisions[state.ID] = state.Revision
		// A recording still on its first attempt has no words to rely on, so
		// finishing it cannot make an answer wrong.
		if state.HasText {
			conversation.Sources[state.ID] = state.Revision
		}
	}
	for id, revision := range read {
		if current, exists := revisions[id]; !exists || current != revision {
			return nil, ErrChatSourceChanged
		}
	}

	superseded := make([]bool, len(messages))
	for i, message := range messages {
		if sources, ok := recorded[message.ID]; ok {
			for id, revision := range sources {
				// A deleted recording was not replaced. Its answers stay as
				// the history of what was asked.
				if current, exists := revisions[id]; exists && current != revision {
					superseded[i] = true
				}
			}
			continue
		}
		for _, state := range states {
			if state.unrecordedAnswerIsStale(message.CreatedAt, session.ItemType == "audio" || cited[i][state.ID]) {
				superseded[i] = true
				break
			}
		}
		// A question and its answer stand or fall together. Without this the
		// model could be shown a question whose answer was withheld.
		if superseded[i] && message.Role == "assistant" && i > 0 && messages[i-1].Role == "user" && recorded[messages[i-1].ID] == nil {
			superseded[i-1] = true
		}
	}
	for i, message := range messages {
		if !superseded[i] {
			conversation.Current = append(conversation.Current, message)
			continue
		}
		// These point at passages that no longer exist.
		message.Citations = json.RawMessage(`[]`)
		conversation.Superseded = append(conversation.Superseded, message)
	}
	return conversation, nil
}

// unrecordedAnswerIsStale decides for an answer that did not record its
// revisions: one from before this change, or from an old server still running
// during a deploy. reliedOn means the answer certainly used this recording,
// rather than merely sharing a collection with it.
//
// Its timestamp cannot be trusted. An old server can read the old words and
// save the answer after a new server has published new ones. So once a
// recording has been replaced, no such answer about it counts as current. That
// can set aside a correct answer, which costs one more question. Showing a
// wrong one as current would cost more.
func (s chatSourceState) unrecordedAnswerIsStale(moment time.Time, reliedOn bool) bool {
	switch {
	case s.Revision == 0:
		// Nothing has been replaced since tracking began.
		return false
	case s.Revision >= 2:
		return reliedOn || (s.AddedAt != nil && !s.AddedAt.After(moment))
	default:
		// Revision 1 is a first result, except when an older server replaced
		// a transcript from before tracking. Its passages are then newer than
		// the answer, or missing, which a first result with answers never has.
		return reliedOn && (s.PublishedAt == nil || moment.Before(*s.PublishedAt))
	}
}

// CheckChatSources reports ErrChatSourceChanged if any transcript changed
// since it was read. It runs before a provider call so an answer that could
// not be saved is never requested or charged. SaveChatTurn decides for real.
func (db *DB) CheckChatSources(ctx context.Context, sources ChatSources) error {
	return compareChatSources(ctx, db, sources, "")
}

func compareChatSources(ctx context.Context, q sqlx.QueryerContext, sources ChatSources, lock string) error {
	if len(sources) == 0 {
		return nil
	}
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	var rows []struct {
		ID       string `db:"id"`
		Revision int64  `db:"source_revision"`
	}
	// A fixed order keeps two answers over the same recordings from locking
	// them in opposite directions.
	if err := sqlx.SelectContext(ctx, q, &rows, `
		SELECT id, source_revision FROM audio_transcriptions
		WHERE id = ANY($1::uuid[]) ORDER BY id `+lock, pq.Array(ids)); err != nil {
		return fmt.Errorf("check chat sources: %w", err)
	}
	// A deleted recording is missing here. Its words are gone too.
	if len(rows) != len(sources) {
		return ErrChatSourceChanged
	}
	for _, row := range rows {
		if sources[row.ID] != row.Revision {
			return ErrChatSourceChanged
		}
	}
	return nil
}

// chatSessionBusyRetries allows about two seconds for whoever holds the
// conversation to finish, like revokeSourceJobs.
const chatSessionBusyRetries = 11

// SaveChatTurn stores a question and its answer together, but only while
// every transcript behind the answer is still the published one. The shared
// row locks make a concurrent publication wait until the turn is committed,
// or make this wait and then see the new revision. Nothing is saved on
// refusal, so a late answer can neither appear nor seed a later one.
//
// Lock order: recordings by ID, then the conversation, and it never waits for
// the conversation. Servers from before this change lock a recording and then
// its conversation when they publish, while account deletion locks them the
// other way round. No single order suits both, so this gives up its locks and
// starts again instead of waiting for the second one.
func (db *DB) SaveChatTurn(ctx context.Context, sources ChatSources, question, answer *models.TranscriptChatMessage) error {
	for attempt := 0; ; attempt++ {
		err := db.trySaveChatTurn(ctx, sources, question, answer)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" || attempt >= chatSessionBusyRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After((5 * time.Millisecond) << min(attempt, 6)):
		}
	}
}

func (db *DB) trySaveChatTurn(ctx context.Context, sources ChatSources, question, answer *models.TranscriptChatMessage) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin chat turn: %w", err)
	}
	defer tx.Rollback()
	if err := compareChatSources(ctx, tx, sources, "FOR SHARE"); err != nil {
		return err
	}
	var sessionID string
	if err := tx.GetContext(ctx, &sessionID,
		`SELECT id FROM transcript_chat_sessions WHERE id = $1 FOR NO KEY UPDATE NOWAIT`, question.SessionID); err != nil {
		return fmt.Errorf("lock chat session: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE transcript_chat_sessions SET updated_at = NOW() WHERE id = $1`, sessionID); err != nil {
		return fmt.Errorf("touch chat session: %w", err)
	}

	answer.ID = uuid.NewString()
	stored := *question
	if stored.Citations, err = encodeChatSources(sources, answer.ID); err != nil {
		return fmt.Errorf("record chat sources: %w", err)
	}
	if err := insertChatMessage(ctx, tx, &stored); err != nil {
		return err
	}
	if err := insertChatMessage(ctx, tx, answer); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit chat turn: %w", err)
	}
	question.ID, question.CreatedAt, question.Citations = stored.ID, stored.CreatedAt, json.RawMessage(`[]`)
	return nil
}

// insertChatMessage uses clock_timestamp(), not the column default. NOW() is
// when the transaction began, so a question and its answer would share one
// timestamp and could be read back in either order.
func insertChatMessage(ctx context.Context, q sqlx.QueryerContext, msg *models.TranscriptChatMessage) error {
	if len(msg.Citations) == 0 {
		msg.Citations = []byte(`[]`)
	}
	if msg.ID == "" {
		msg.ID = uuid.NewString()
	}
	if err := q.QueryRowxContext(ctx, `
		INSERT INTO transcript_chat_messages (id, session_id, role, content, model_used, citations, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp())
		RETURNING created_at`,
		msg.ID, msg.SessionID, msg.Role, msg.Content, msg.ModelUsed, msg.Citations,
	).Scan(&msg.CreatedAt); err != nil {
		return fmt.Errorf("failed to create chat message: %w", err)
	}
	return nil
}
