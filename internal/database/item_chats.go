package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
)

// ErrChatItemDeleted means a recording or PDF was deleted, and its
// conversation went with it. Nothing may bring that conversation back.
var ErrChatItemDeleted = errors.New("the item was deleted together with its conversation")

// chatItemTables holds the item types whose conversations no foreign key
// protects. A video's conversation has one (transcript_id).
var chatItemTables = map[string]string{
	"audio": "audio_transcriptions",
	"pdf":   "pdf_extractions",
}

// lockItemOwners keeps the account that owns an item from being deleted until
// this transaction ends. Call it before locking the item.
//
// Account deletion locks the account, then conversations, then items. Deleting
// an item locks the item first and its conversations second, and opening a
// conversation locks the item and then, through the foreign key, the account.
// Either could deadlock with account deletion. Starting with the account, as
// account deletion does, makes them take turns instead. The lock is the one a
// foreign key check takes, so ordinary work on the account does not wait.
func lockItemOwners(ctx context.Context, tx *sqlx.Tx, table, itemID string) error {
	for _, query := range []string{
		`SELECT 1 FROM users WHERE id = (SELECT user_id FROM ` + table + ` WHERE id = $1) FOR KEY SHARE`,
		`SELECT 1 FROM api_keys WHERE id = (SELECT api_key_id FROM ` + table + ` WHERE id = $1) FOR KEY SHARE`,
	} {
		if _, err := tx.ExecContext(ctx, query, itemID); err != nil {
			return fmt.Errorf("lock item owner: %w", err)
		}
	}
	return nil
}

// requireChatItem holds the item until a new conversation about it commits.
// A deletion either waits and then removes the conversation too, or has
// already won, and then there is nothing left to talk about.
func requireChatItem(ctx context.Context, tx *sqlx.Tx, itemType, itemID string) error {
	table, ok := chatItemTables[itemType]
	if !ok {
		return nil
	}
	if err := lockItemOwners(ctx, tx, table, itemID); err != nil {
		return err
	}
	var id string
	err := tx.GetContext(ctx, &id, `SELECT id FROM `+table+` WHERE id = $1 FOR KEY SHARE`, itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrChatItemDeleted
	}
	if err != nil {
		return fmt.Errorf("lock chat item: %w", err)
	}
	return nil
}

// CheckChatItem reports ErrChatItemDeleted if the PDF or video behind a
// question is gone. It runs before a provider call, like CheckChatSources,
// which already covers recordings. SaveChatTurn decides for real.
func (db *DB) CheckChatItem(ctx context.Context, itemType, itemID string) error {
	var query string
	switch itemType {
	case "pdf":
		query = `SELECT EXISTS (SELECT 1 FROM pdf_extractions WHERE id = $1)`
	case "transcript":
		query = `SELECT EXISTS (SELECT 1 FROM transcripts WHERE id = $1)`
	default:
		return nil
	}
	var exists bool
	if err := db.GetContext(ctx, &exists, query, itemID); err != nil {
		return fmt.Errorf("check chat item: %w", err)
	}
	if !exists {
		return ErrChatItemDeleted
	}
	return nil
}

// deleteItemChats removes every conversation about an item, whoever started
// it. Messages cascade. Call it in the transaction that deletes the item,
// after that delete has proved the caller may do so. An answer being saved
// holds the conversation and waits for nothing else, so this can wait for it.
func deleteItemChats(ctx context.Context, tx *sqlx.Tx, itemType, itemID string) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM transcript_chat_sessions WHERE item_type = $1 AND item_id = $2`, itemType, itemID); err != nil {
		return fmt.Errorf("delete item conversations: %w", err)
	}
	return nil
}
