package database

import (
	"context"
	"database/sql"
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
// change, which read the table with SELECT *. Those servers return the records
// from GET .../chat, and their web and iOS clients ignore them, so a rollback
// clears them (docs/PROCESSING_LEASE_FENCING.md). SegmentID stays empty so the
// record still decodes as a citation there.
type chatSourceRecord struct {
	SegmentID string `json:"segment_id"`
	ItemType  string `json:"item_type"`
	ItemID    string `json:"item_id"`
	Revision  *int64 `json:"source_revision,omitempty"`
	// AnswerID names the answer these sources vouch for. Position is not
	// enough: an older server can save its own answer in between. Every record
	// has one and ordinary citations never do, which tells them apart.
	AnswerID string `json:"answer_id,omitempty"`
}

func encodeChatSources(sources ChatSources, answerID string) (json.RawMessage, error) {
	records := make([]chatSourceRecord, 0, len(sources))
	for id, revision := range sources {
		records = append(records, chatSourceRecord{ItemType: "audio", ItemID: id, Revision: &revision, AnswerID: answerID})
	}
	if len(records) == 0 {
		// "Used no recording" is a fact too. Without it the answer would look
		// like one from before this change and be set aside.
		records = append(records, chatSourceRecord{AnswerID: answerID})
	}
	return json.Marshal(records)
}

// chatSourceState is one existing recording as it relates to a conversation,
// or a cited PDF or video, which has only an ID.
type chatSourceState struct {
	ID       string `db:"id"`
	Revision int64  `db:"source_revision"`
	HasText  bool   `db:"has_text"`
	// PublishedAt is when the current passages were written.
	PublishedAt *time.Time `db:"published_at"`
	// Member means the recording belongs to the collection now.
	Member bool `db:"member"`
}

// LoadChatConversation reads a conversation and sorts out which answers still
// match the published transcripts. A turn saved by SaveChatTurn carries the
// revisions it was based on, so that is an exact comparison. Without that
// record a collection answer is always set aside, and an item answer goes
// through unrecordedItemAnswerIsStale.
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
	limit = normalizeChatMessageLimit(limit)
	messages, err := db.ListChatMessages(ctx, session.ID, limit)
	if err != nil {
		return nil, err
	}
	// The limit can cut off a question and keep its answer. The record went
	// with the question, so the answer can no longer be judged.
	if len(messages) == limit {
		for len(messages) > 0 && messages[0].Role == "assistant" {
			messages = messages[1:]
		}
	}

	// An answer can rest on a recording that has since left the collection, so
	// recorded sources are looked up by ID as well.
	recorded := map[string]ChatSources{} // by message ID
	ids := []string{}
	if session.ItemType == "audio" {
		ids = append(ids, session.ItemID)
	}
	for id := range read {
		ids = append(ids, id)
	}
	for i := range messages {
		// Only questions carry records. They are bookkeeping, not something
		// to show.
		if messages[i].Role != "user" || len(messages[i].Citations) == 0 {
			continue
		}
		var records []chatSourceRecord
		if err := json.Unmarshal(messages[i].Citations, &records); err != nil {
			return nil, fmt.Errorf("read chat sources: %w", err)
		}
		messages[i].Citations = json.RawMessage(`[]`)
		for _, record := range records {
			if record.AnswerID == "" {
				continue
			}
			if recorded[record.AnswerID] == nil {
				sources := ChatSources{}
				recorded[messages[i].ID], recorded[record.AnswerID] = sources, sources
			}
			if record.Revision != nil {
				recorded[record.AnswerID][record.ItemID] = *record.Revision
				ids = append(ids, record.ItemID)
			}
		}
	}
	// PDFs and videos have no revision, so a record does not name them. The
	// ones a collection answer cites are looked up too, because they can be
	// deleted. Every record is read by now, so message order does not matter.
	cited := []string{}
	var collectionID *string
	if session.ItemType == "collection" {
		collectionID = &session.ItemID
		for _, message := range messages {
			sources := recorded[message.ID]
			if message.Role != "assistant" || sources == nil {
				continue
			}
			var citations []models.Citation
			if err := json.Unmarshal(message.Citations, &citations); err != nil {
				return nil, fmt.Errorf("read chat citations: %w", err)
			}
			for _, citation := range citations {
				if citation.ItemType == "pdf" || citation.ItemType == "transcript" {
					// The question shares this map, so it follows its answer.
					sources[citation.ItemID] = 0
					cited = append(cited, citation.ItemID)
				}
			}
		}
	}

	// An item that was deleted does not come back from this. A PDF or video
	// never changes, so it only has to exist.
	var states []chatSourceState
	if collectionID != nil || len(ids) > 0 {
		if err := db.SelectContext(ctx, &states, `
			WITH members AS (
				SELECT item_id FROM collection_items
				WHERE collection_id = $1::uuid AND item_type = 'audio'
			)
			SELECT a.id, a.source_revision,
				COALESCE(btrim(a.transcript_text, E' \t\n\r') <> '', false) AS has_text,
				(SELECT MIN(s.created_at) FROM media_segments s
				 WHERE s.item_type = 'audio' AND s.item_id = a.id) AS published_at,
				a.id IN (SELECT item_id FROM members) AS member
			FROM audio_transcriptions a
			WHERE a.id IN (SELECT item_id FROM members UNION SELECT unnest($2::uuid[]))
			UNION ALL
			SELECT id, 0, false, NULL, false FROM pdf_extractions WHERE id = ANY($3::uuid[])
			UNION ALL
			SELECT id, 0, false, NULL, false FROM transcripts WHERE id = ANY($3::uuid[])`,
			collectionID, pq.Array(ids), pq.Array(cited)); err != nil {
			return nil, fmt.Errorf("load chat sources: %w", err)
		}
	}
	current := make(map[string]chatSourceState, len(states))
	for _, state := range states {
		current[state.ID] = state
	}
	// A deleted recording may have been replaced first, and its revision went
	// with it. Deleting it must not bring back an answer that the replacement
	// had set aside, so a missing recording counts as moved.
	moved := func(sources ChatSources) bool {
		for id, revision := range sources {
			if state, exists := current[id]; !exists || state.Revision != revision {
				return true
			}
		}
		return false
	}
	if moved(read) {
		return nil, ErrChatSourceChanged
	}

	conversation := &ChatConversation{
		Current:    []models.TranscriptChatMessage{},
		Superseded: []models.TranscriptChatMessage{},
		Sources:    ChatSources{},
	}
	// Sources are what a new answer can rest on: the item itself or the
	// members of the collection, whatever the caller has read, and the
	// recordings behind the answers that go back to the model. An answer that
	// was set aside does not count, or a recording that left the collection
	// would hold on to every later answer.
	relied := map[string]bool{session.ItemID: true}
	for id := range read {
		relied[id] = true
	}
	for _, message := range messages {
		sources, known := recorded[message.ID]
		superseded := false
		switch {
		case known:
			superseded = moved(sources)
		case session.ItemType == "collection":
			// Nothing left in the database proves which transcripts this used.
			// Its citations can be incomplete, its timestamp can be later than
			// a replacement, and recordings come and go. An answer that might
			// be wrong is set aside, and asking again costs one question.
			superseded = true
			message.SourceUntracked = true
		case session.ItemType == "audio":
			state, exists := current[session.ItemID]
			superseded = !exists || state.unrecordedItemAnswerIsStale(message.CreatedAt)
		}
		if superseded {
			// These point at passages that may no longer exist.
			message.Citations = json.RawMessage(`[]`)
			conversation.Superseded = append(conversation.Superseded, message)
			continue
		}
		conversation.Current = append(conversation.Current, message)
		for id := range sources {
			relied[id] = true
		}
	}
	for _, state := range states {
		// A recording still on its first attempt has no words to rely on, so
		// finishing it cannot make an answer wrong.
		if state.HasText && (state.Member || relied[state.ID]) {
			conversation.Sources[state.ID] = state.Revision
		}
	}
	return conversation, nil
}

// unrecordedItemAnswerIsStale decides for an answer in a recording's own chat
// that did not record its revision: one from before this change, or from an
// old server still running during a deploy.
//
// Its timestamp cannot be trusted. An old server can read the old words and
// save the answer after a new server has published new ones. So once the
// recording has been replaced, no such answer counts as current. That can set
// aside a correct answer, which costs one more question. Showing a wrong one
// as current would cost more.
//
// Only servers from before #151 could replace a transcript without reaching
// revision 2, and they deleted this conversation when they did. So at revision
// 0 what is left is current, even if the passages were filled in later. At
// revision 1 the passages are newer than the answer, or missing, only if such
// a server replaced the transcript.
//
// The rollback cleanup in docs/PROCESSING_LEASE_FENCING.md repeats this rule
// in SQL. It then sets every revision to 0, because all it leaves is current.
func (s chatSourceState) unrecordedItemAnswerIsStale(moment time.Time) bool {
	return s.Revision >= 2 ||
		(s.Revision == 1 && (s.PublishedAt == nil || moment.Before(*s.PublishedAt)))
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
// refusal, so a late answer can neither appear nor seed a later one. If the
// item itself is gone, so is the conversation, and the result is
// ErrChatItemDeleted or ErrChatSourceChanged.
//
// Lock order: recordings by ID, then the conversation, and it never waits for
// the conversation. Deleting an item locks a recording and then deletes its
// conversation, as publishing did on servers from before #194. Account deletion
// locks them the other way round. No single order suits both, so this gives up
// its locks and starts again instead of waiting for the second one.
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
	// Deleting an item removes its conversation. The item is checked as well
	// because an older server leaves the conversation behind.
	err = tx.GetContext(ctx, &sessionID, `
		SELECT s.id FROM transcript_chat_sessions s
		WHERE s.id = $1
		  AND (s.item_type <> 'audio' OR EXISTS (SELECT 1 FROM audio_transcriptions a WHERE a.id = s.item_id))
		  AND (s.item_type <> 'pdf' OR EXISTS (SELECT 1 FROM pdf_extractions p WHERE p.id = s.item_id))
		FOR NO KEY UPDATE OF s NOWAIT`, question.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrChatItemDeleted
	}
	if err != nil {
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
