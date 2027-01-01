# Conversations left behind by deleted items (#191)

Issue: [#191](https://github.com/Shimizu-Technology/media-tools-api/issues/191)

Until this release, deleting a recording or PDF left its conversation in `transcript_chat_sessions` and `transcript_chat_messages`. Those messages can quote the deleted item. Deleting an item now removes every conversation about it in the same transaction, but the rows that older servers left behind need a one-time cleanup.

**The cleanup is a permanent production data change and needs Leon's explicit approval.** Nothing runs it automatically. Count first, and report the numbers.

## When to run it

Run it after every instance from before this release has stopped. An older instance still leaves a conversation behind each time it deletes an item. It can also open a new conversation for an item that was deleted a moment earlier. The count can run at any time.

## 1. Count (read-only)

Confirm the target first with `SELECT current_database(), inet_server_addr();`. Start with `BEGIN READ ONLY;` so the session cannot write, run the query, then `ROLLBACK;`. No rows means there is nothing to clean up. The query returns totals only, never message text.

<!-- orphan-count: TestOrphanedItemChatCleanup runs this block -->
```sql
SELECT s.item_type,
       count(DISTINCT s.id) AS conversations,
       count(m.id) AS messages
FROM transcript_chat_sessions s
LEFT JOIN transcript_chat_messages m ON m.session_id = s.id
WHERE (s.item_type = 'audio' AND NOT EXISTS (SELECT 1 FROM audio_transcriptions a WHERE a.id = s.item_id))
   OR (s.item_type = 'pdf' AND NOT EXISTS (SELECT 1 FROM pdf_extractions p WHERE p.id = s.item_id))
GROUP BY s.item_type
ORDER BY s.item_type;
```

## 2. Clean up (only with approval)

Run `BEGIN;`, then the statement. Messages are removed with their conversation. `DELETE n` must equal the sum of `conversations` from a count taken just before. If it does, `COMMIT;`. If not, `ROLLBACK;` and find out why. After the commit, the count returns no rows.

<!-- orphan-cleanup: TestOrphanedItemChatCleanup runs this block -->
```sql
DELETE FROM transcript_chat_sessions s
WHERE (s.item_type = 'audio' AND NOT EXISTS (SELECT 1 FROM audio_transcriptions a WHERE a.id = s.item_id))
   OR (s.item_type = 'pdf' AND NOT EXISTS (SELECT 1 FROM pdf_extractions p WHERE p.id = s.item_id));
```

There is no undo after the commit except a database restore. Conversations about videos are not affected, because a foreign key already removes them with the video. Collection conversations are not touched either.

## What the code guarantees now

- **Delete** locks the account, then the item, and then removes the item's conversations. Account deletion also starts with the account, so the two take turns instead of deadlocking.
- **An answer that finishes after the delete** is refused and saves nothing. For a PDF the API returns 404 `not_found`. For a recording it returns 409 `source_changed`, and asking again returns 404.
- **Opening a conversation** locks the item first, so a request that overlaps a delete cannot create a conversation for an item that is gone.
- **Collection conversations are kept.** A turn that used a deleted recording was already set aside (`superseded_messages`). A turn whose answer cites a deleted PDF or video is now set aside too, so it is not shown as current or sent to the model. The text of these turns stays in the collection's conversation. An answer that used a PDF or video without citing it cannot be recognized and stays current.
