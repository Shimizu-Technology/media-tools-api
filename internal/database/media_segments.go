package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// mediaSegmentBatchSize bounds each multi-row INSERT statement so long
// transcripts finalize in a handful of round trips while staying well under
// PostgreSQL's 65,535-parameter extended-protocol limit (2 + 500*5 = 2,502).
const mediaSegmentBatchSize = 500

const mediaSegmentColumns = `
	id, item_type, item_id, ordinal, start_ms, end_ms, page_number, text, created_at
`

func validMediaItemType(itemType string) bool {
	switch itemType {
	case "transcript", "audio", "pdf":
		return true
	default:
		return false
	}
}

// EnsureLegacyMediaSegments fills an empty legacy item only. Both a
// foreground chat and a summary worker can observe the same missing evidence.
// Serialize on the real parent, then check the text and existing segments
// again so a late request cannot restore deleted or superseded content.
func (db *DB) EnsureLegacyMediaSegments(ctx context.Context, itemType, itemID, text string, segments []models.MediaSegment, claim *JobLease) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if claim != nil {
		kind, id := "audio_summary", itemID
		if itemType == "transcript" {
			kind = "summary_generation"
			err := tx.GetContext(ctx, &id, `SELECT s.id FROM summaries s JOIN background_jobs j ON j.resource_id=s.id WHERE j.id=$1 AND s.transcript_id=$2`, claim.JobID, itemID)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrJobLeaseLost
			}
			if err != nil {
				return err
			}
		} else if itemType != "audio" {
			return ErrJobLeaseLost
		}
		if _, err := lockJobLeaseTx(ctx, tx, *claim, kind, id); err != nil {
			return err
		}
	}
	var query string
	switch itemType {
	case "audio":
		query = `SELECT 1 FROM audio_transcriptions WHERE id=$1 AND transcript_text=$2 FOR UPDATE`
	case "transcript":
		query = `SELECT 1 FROM transcripts WHERE id=$1 AND transcript_text=$2 FOR UPDATE`
	case "pdf":
		query = `SELECT 1 FROM pdf_extractions WHERE id=$1 AND text_content=$2 FOR UPDATE`
	default:
		return fmt.Errorf("unsupported media item type %q", itemType)
	}
	var parent int
	if err := tx.GetContext(ctx, &parent, query, itemID, text); err != nil {
		return fmt.Errorf("legacy evidence source unavailable: %w", err)
	}
	var exists bool
	if err := tx.GetContext(ctx, &exists, `SELECT EXISTS(SELECT FROM media_segments WHERE item_type=$1 AND item_id=$2)`, itemType, itemID); err != nil {
		return err
	}
	if !exists {
		if err := replaceMediaSegmentsTx(ctx, tx, itemType, itemID, segments); err != nil {
			return err
		}
	}
	if claim != nil {
		if err := verifyJobLeaseActiveTx(ctx, tx, *claim); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Keep the original position even when a blank passage is omitted.
type pendingMediaSegment struct {
	ordinal int
	text    string
}

func replaceMediaSegmentsTx(ctx context.Context, tx *sqlx.Tx, itemType, itemID string, segments []models.MediaSegment) error {
	// Serialise replacements for one polymorphic parent. Legacy backfills can be
	// triggered by chat and summary requests at the same time; without this
	// transaction-scoped lock both could delete, then collide on ordinal 0.
	if _, err := tx.ExecContext(ctx,
		// All callers have locked or created the parent in this transaction.
		// Mark only that item so the trigger can reject older writers.
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0)), set_config('app.segment_parent', $1, true)`,
		itemType+":"+strings.ToLower(itemID),
	); err != nil {
		return fmt.Errorf("lock media segment replacement: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM media_segments WHERE item_type = $1 AND item_id = $2`,
		itemType, itemID,
	); err != nil {
		return fmt.Errorf("delete existing media segments: %w", err)
	}

	pending := make([]pendingMediaSegment, 0, len(segments))
	for index := range segments {
		text := strings.TrimSpace(segments[index].Text)
		if text == "" {
			continue
		}
		pending = append(pending, pendingMediaSegment{
			ordinal: index,
			text:    text,
		})
	}
	if len(pending) == 0 {
		return nil
	}

	for start := 0; start < len(pending); start += mediaSegmentBatchSize {
		end := start + mediaSegmentBatchSize
		if end > len(pending) {
			end = len(pending)
		}
		if err := insertMediaSegmentBatchTx(ctx, tx, itemType, itemID, segments, pending[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func insertMediaSegmentBatchTx(
	ctx context.Context,
	tx *sqlx.Tx,
	itemType, itemID string,
	segments []models.MediaSegment,
	batch []pendingMediaSegment,
) error {
	var query strings.Builder
	query.WriteString(`
		INSERT INTO media_segments (
			item_type, item_id, ordinal, start_ms, end_ms, page_number, text
		)
		VALUES `)

	args := make([]any, 0, 2+len(batch)*5)
	args = append(args, itemType, itemID)

	// RETURNING has no ordering guarantee. Match by the original ordinal
	// so each citation receives the ID of its own passage.
	expected := make(map[int]string, len(batch))
	for i, item := range batch {
		if i > 0 {
			query.WriteString(", ")
		}
		base := 3 + i*5
		fmt.Fprintf(&query, "($1, $2, $%d, $%d, $%d, $%d, $%d)", base, base+1, base+2, base+3, base+4)
		seg := &segments[item.ordinal]
		args = append(args,
			item.ordinal,
			seg.StartMS,
			seg.EndMS,
			seg.PageNumber,
			item.text,
		)
		expected[item.ordinal] = item.text
	}
	query.WriteString("\n\t\tRETURNING ordinal, id, created_at")

	rows, err := tx.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return fmt.Errorf("insert media segment batch [%d..%d]: %w", batch[0].ordinal, batch[len(batch)-1].ordinal, err)
	}
	// Release the transaction connection even on a scan or validation error.
	defer rows.Close()

	returned := 0
	for rows.Next() {
		var ordinal int
		var id string
		var createdAt time.Time
		if err := rows.Scan(&ordinal, &id, &createdAt); err != nil {
			return fmt.Errorf("scan inserted media segment: %w", err)
		}
		text, ok := expected[ordinal]
		if !ok {
			return fmt.Errorf("unexpected or duplicate media segment ordinal %d returned", ordinal)
		}
		delete(expected, ordinal)
		seg := &segments[ordinal]
		seg.ItemType = itemType
		seg.ItemID = itemID
		seg.Ordinal = ordinal
		seg.Text = text
		seg.ID = id
		seg.CreatedAt = createdAt
		returned++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate inserted media segments [%d..%d]: %w", batch[0].ordinal, batch[len(batch)-1].ordinal, err)
	}
	if returned != len(batch) || len(expected) != 0 {
		return fmt.Errorf("inserted media segment count mismatch: returned %d, expected %d", returned, len(batch))
	}
	return nil
}

// CreatePDFExtractionWithSegments publishes the extracted document and its
// page-addressable evidence together. Readers can never observe a completed
// PDF whose citation targets have not been written yet.
func (db *DB) CreatePDFExtractionWithSegments(
	ctx context.Context,
	pdf *models.PDFExtraction,
	segments []models.MediaSegment,
) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin PDF extraction completion: %w", err)
	}
	defer tx.Rollback()

	err = tx.QueryRowContext(ctx, `
		INSERT INTO pdf_extractions (
			filename, original_name, page_count, text_content, word_count,
			status, error_message, user_id, api_key_id
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id, created_at`,
		pdf.Filename,
		pdf.OriginalName,
		pdf.PageCount,
		pdf.TextContent,
		pdf.WordCount,
		pdf.Status,
		pdf.ErrorMessage,
		pdf.UserID,
		pdf.APIKeyID,
	).Scan(&pdf.ID, &pdf.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert PDF extraction: %w", err)
	}
	if err := replaceMediaSegmentsTx(ctx, tx, "pdf", pdf.ID, segments); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit PDF extraction completion: %w", err)
	}
	return nil
}

// CompleteTranscriptWithSegments makes the completed transcript and its
// evidence visible in one transaction.
func (db *DB) CompleteTranscriptWithSegments(ctx context.Context, transcript *models.Transcript, segments []models.MediaSegment) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transcript completion: %w", err)
	}
	defer tx.Rollback()

	err = tx.QueryRowContext(ctx, `
		UPDATE transcripts
		SET title = $2, channel_name = $3, duration = $4, language = $5,
			transcript_text = $6, word_count = $7, status = $8,
			error_message = $9, updated_at = NOW()
		WHERE id = $1 AND status IN ('pending', 'processing')
		RETURNING updated_at`,
		transcript.ID,
		transcript.Title,
		transcript.ChannelName,
		transcript.Duration,
		transcript.Language,
		transcript.TranscriptText,
		transcript.WordCount,
		transcript.Status,
		transcript.ErrorMessage,
	).Scan(&transcript.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("transcript is no longer active")
	}
	if err != nil {
		return fmt.Errorf("complete transcript: %w", err)
	}
	if err := replaceMediaSegmentsTx(ctx, tx, "transcript", transcript.ID, segments); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transcript completion: %w", err)
	}
	return nil
}

// ListMediaSegments returns source evidence in playback/document order.
func (db *DB) ListMediaSegments(ctx context.Context, itemType, itemID string) ([]models.MediaSegment, error) {
	if !validMediaItemType(itemType) {
		return nil, fmt.Errorf("unsupported media item type %q", itemType)
	}
	var segments []models.MediaSegment
	if err := db.SelectContext(ctx, &segments, `
		SELECT `+mediaSegmentColumns+`
		FROM media_segments
		WHERE item_type = $1 AND item_id = $2
		ORDER BY ordinal ASC`,
		itemType, itemID,
	); err != nil {
		return nil, fmt.Errorf("list media segments: %w", err)
	}
	if segments == nil {
		segments = []models.MediaSegment{}
	}
	return segments, nil
}

// These fold the accents people type in names and places, so "Hagåtña" finds
// "Hagatna". Punctuation that joins words becomes a space, because PostgreSQL
// reads "opening.Carlos" as one host name. translate deletes the characters at
// the end of foldFrom that have no partner: accents stored separately from
// their letter.
const (
	foldFrom = "áàâäãåéèêëíìîïóòôöõúùûüñçÁÀÂÄÃÅÉÈÊËÍÌÎÏÓÒÔÖÕÚÙÛÜÑÇ/.-_" + "\u0300\u0301\u0302\u0303\u0308\u030a\u0327"
	foldTo   = "aaaaaaeeeeiiiiooooouuuuncAAAAAAEEEEIIIIOOOOOUUUUNC    "
)

// MatchMediaSegments finds the passages of one item that contain any of the
// terms, in any English form and without stop words. Each term is a list of
// spellings that count as the same word. The result maps a passage ID to the
// indexes of the terms in it. A word listed under two terms counts for the
// first.
//
// The stored search_vector keeps exact word forms, which the library search
// needs. Stemming 2,900 passages here takes about a tenth of a second and
// avoids a second index.
func (db *DB) MatchMediaSegments(ctx context.Context, itemType, itemID string, terms [][]string) (map[string][]int, error) {
	if !validMediaItemType(itemType) {
		return nil, fmt.Errorf("unsupported media item type %q", itemType)
	}
	var words []string
	var owners []int64
	for index, term := range terms {
		for _, word := range term {
			words = append(words, word)
			owners = append(owners, int64(index))
		}
	}
	matches := map[string][]int{}
	if len(words) == 0 {
		return matches, nil
	}
	var rows []struct {
		ID   string `db:"id"`
		Term int    `db:"term"`
	}
	if err := db.SelectContext(ctx, &rows, `
		WITH wanted AS MATERIALIZED (
			SELECT l.lexeme, MIN(w.term) AS term
			FROM unnest($3::text[], $4::bigint[]) AS w(word, term)
			CROSS JOIN LATERAL unnest(to_tsvector('english', translate(w.word, $5::text, $6::text))) AS l
			GROUP BY l.lexeme
		)
		SELECT DISTINCT m.id, wanted.term
		FROM media_segments AS m
		CROSS JOIN LATERAL unnest(to_tsvector('english', translate(m.text, $5::text, $6::text))) AS l
		INNER JOIN wanted ON wanted.lexeme = l.lexeme
		WHERE m.item_type = $1 AND m.item_id = $2`,
		itemType, itemID, pq.Array(words), pq.Array(owners), foldFrom, foldTo,
	); err != nil {
		return nil, fmt.Errorf("match media segments: %w", err)
	}
	for _, row := range rows {
		matches[row.ID] = append(matches[row.ID], row.Term)
	}
	return matches, nil
}
