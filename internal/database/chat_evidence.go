package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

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

// chatSourceState is one recording as it relates to a conversation.
type chatSourceState struct {
	ID       string `db:"id"`
	Revision int64  `db:"source_revision"`
	HasText  bool   `db:"has_text"`
	// PublishedAt is when the current passages were written. Publication
	// replaces them all in one transaction, so the oldest marks the cutover.
	PublishedAt *time.Time `db:"published_at"`
	// AddedAt is set while the recording belongs to the collection.
	AddedAt *time.Time `db:"added_at"`
}

// LoadChatConversation reads a conversation and sorts out which answers still
// match the published transcripts.
//
// No column stores what an answer was based on. It follows from two facts that
// SaveChatTurn and publication guarantee: an answer is saved only while its
// source is still current, and both stamp their rows with the database clock
// after taking the recording's row lock. An answer older than the passages
// that are current now must therefore have come from earlier ones.
//
// The order of the reads matters. Messages come first, so a replacement that
// lands in between marks them superseded instead of slipping past. Callers
// must read evidence after this returns, so that Sources is never newer than
// the evidence it vouches for.
func (db *DB) LoadChatConversation(ctx context.Context, session *models.TranscriptChatSession, limit int) (*ChatConversation, error) {
	messages, err := db.ListChatMessages(ctx, session.ID, limit)
	if err != nil {
		return nil, err
	}

	// An answer can cite a recording that has since left the collection.
	cited := make([]map[string]bool, len(messages))
	ids := []string{}
	if session.ItemType == "audio" {
		ids = append(ids, session.ItemID)
	}
	for i := range messages {
		var citations []models.Citation
		if len(messages[i].Citations) > 0 {
			if err := json.Unmarshal(messages[i].Citations, &citations); err != nil {
				return nil, fmt.Errorf("read chat citations: %w", err)
			}
		}
		cited[i] = map[string]bool{}
		for _, citation := range citations {
			if citation.ItemType == "audio" {
				cited[i][citation.ItemID] = true
				ids = append(ids, citation.ItemID)
			}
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
	for _, state := range states {
		// A recording still on its first attempt has no words to rely on, so
		// finishing it cannot make an answer wrong.
		if state.HasText {
			conversation.Sources[state.ID] = state.Revision
		}
	}

	superseded := make([]bool, len(messages))
	for i, message := range messages {
		for _, state := range states {
			if state.replacedSince(message.CreatedAt, session.ItemType == "audio" || cited[i][state.ID]) {
				superseded[i] = true
				break
			}
		}
		// A question and its answer stand or fall together. Without this the
		// model could be shown a question whose answer was withheld.
		if superseded[i] && message.Role == "assistant" && i > 0 && messages[i-1].Role == "user" {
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

// replacedSince reports whether the recording's transcript was replaced after
// the given moment. reliedOn means the message certainly used this recording,
// rather than merely sharing a collection with it.
func (s chatSourceState) replacedSince(moment time.Time, reliedOn bool) bool {
	// Revision 0 predates tracking: nothing has been replaced since then, and
	// its passages may have been filled in long after the first answers.
	if s.Revision == 0 {
		return false
	}
	if !reliedOn {
		// Publication counts an untracked earlier transcript as a revision, so
		// 1 always means a first result, which replaced nothing.
		if s.Revision < 2 || s.AddedAt == nil || s.AddedAt.After(moment) {
			return false
		}
	}
	// Every answer is saved after its passages exist. If there are none now,
	// they have not been filled in since the last replacement.
	return s.PublishedAt == nil || moment.Before(*s.PublishedAt)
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

// SaveChatTurn stores a question and its answer together, but only while
// every transcript behind the answer is still the published one. The shared
// row locks make a concurrent publication wait until the turn is committed,
// or make this wait and then see the new revision. Nothing is saved on
// refusal, so a late answer can neither appear nor seed a later one.
func (db *DB) SaveChatTurn(ctx context.Context, sources ChatSources, question, answer *models.TranscriptChatMessage) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin chat turn: %w", err)
	}
	defer tx.Rollback()
	// Conversation before recordings, the order account deletion uses.
	if _, err := tx.ExecContext(ctx,
		`UPDATE transcript_chat_sessions SET updated_at = NOW() WHERE id = $1`, question.SessionID); err != nil {
		return fmt.Errorf("touch chat session: %w", err)
	}
	if err := compareChatSources(ctx, tx, sources, "FOR SHARE"); err != nil {
		return err
	}
	for _, message := range []*models.TranscriptChatMessage{question, answer} {
		if err := insertChatMessage(ctx, tx, message); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit chat turn: %w", err)
	}
	return nil
}

// insertChatMessage uses clock_timestamp(), not the column default. NOW() is
// when the transaction began, which can be before the locks it waited for.
func insertChatMessage(ctx context.Context, q sqlx.QueryerContext, msg *models.TranscriptChatMessage) error {
	if len(msg.Citations) == 0 {
		msg.Citations = []byte(`[]`)
	}
	if err := q.QueryRowxContext(ctx, `
		INSERT INTO transcript_chat_messages (session_id, role, content, model_used, citations, created_at)
		VALUES ($1, $2, $3, $4, $5, clock_timestamp())
		RETURNING id, created_at`,
		msg.SessionID, msg.Role, msg.Content, msg.ModelUsed, msg.Citations,
	).Scan(&msg.ID, &msg.CreatedAt); err != nil {
		return fmt.Errorf("failed to create chat message: %w", err)
	}
	return nil
}
