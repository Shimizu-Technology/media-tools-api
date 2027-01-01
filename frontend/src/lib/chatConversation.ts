import type { ChatItemType, ChatMessage, ChatResponse } from './api';

export type ConversationMessage = ChatMessage & {
  /** The server no longer counts this message as current. */
  superseded?: boolean;
};

/** The saved conversation in the order it happened, with old answers marked. */
export function conversationMessages(response: ChatResponse): ConversationMessage[] {
  const current = response.messages || [];
  const superseded = response.superseded_messages || [];
  if (superseded.length === 0) return current;
  // Each list is already in order. A stable sort keeps a question ahead of its
  // answer even when both fall in the same millisecond.
  return [...superseded.map((message) => ({ ...message, superseded: true })), ...current]
    .sort((a, b) => Date.parse(a.created_at) - Date.parse(b.created_at));
}

/** What Ask again sends from this message. Empty means no button here. */
export function questionFor(messages: ConversationMessage[], index: number): string {
  const message = messages[index];
  if (!message?.superseded) return '';
  // These questions and answers were saved one by one, so two requests at once
  // left Q1, Q2, A1, A2. Nothing says which answer belongs to which question,
  // and only the question itself is safe to send.
  if (message.source_untracked) return message.role === 'user' ? message.content : '';
  if (message.role !== 'assistant') return '';
  // A recorded turn is saved in one piece, with the question right before its
  // answer. A question that is current or has no record belongs to another turn.
  const previous = messages[index - 1];
  return previous?.role === 'user' && previous.superseded && !previous.source_untracked ? previous.content : '';
}

/** The server refused to save an answer because its source was replaced. */
export function isSourceChanged(err: unknown): boolean {
  return typeof err === 'object' && err !== null && (err as { error?: unknown }).error === 'source_changed';
}

export function supersededNote(itemType: ChatItemType, message: ConversationMessage): string {
  // Nobody knows whether anything changed, so the note must not say so.
  if (message.source_untracked) {
    return 'This answer was saved before Media Tools tracked transcript changes. Ask again for an answer based on the current collection.';
  }
  return itemType === 'collection'
    ? 'A recording in this collection was changed or deleted since this answer.'
    : 'This recording’s transcript changed since this answer.';
}
