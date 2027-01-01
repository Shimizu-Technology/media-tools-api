import { describe, expect, it } from 'vitest';
import type { ChatMessage, ChatResponse } from './api';
import { conversationMessages, isSourceChanged, questionFor, supersededNote } from './chatConversation';

const message = (id: string, role: ChatMessage['role'], created_at: string): ChatMessage => ({
  id, role, created_at, session_id: 's', content: `text ${id}`,
});
const response = (messages: ChatMessage[], superseded_messages?: ChatMessage[]): ChatResponse => ({
  session: { id: 's', item_type: 'collection', item_id: 'c', created_at: '', updated_at: '' }, messages, superseded_messages,
});

describe('conversationMessages', () => {
  it('keeps the order of a server that predates superseded answers', () => {
    const messages = [message('b', 'user', '2027-01-01T02:00:00Z'), message('a', 'assistant', '2027-01-01T01:00:00Z')];
    expect(conversationMessages(response(messages))).toEqual(messages);
  });

  it('puts old answers back in time order, marked, with each question before its answer', () => {
    const merged = conversationMessages(response(
      [message('q1', 'user', '2027-01-01T01:00:00.1Z'), message('a1', 'assistant', '2027-01-01T01:00:00.1002Z')],
      // The same instant, written the way Go trims and offsets times.
      [message('q2', 'user', '2027-01-01T11:30:00.5+10:00'), message('a2', 'assistant', '2027-01-01T01:30:00.5001Z')],
    ));
    expect(merged.map((entry) => entry.id)).toEqual(['q1', 'a1', 'q2', 'a2']);
    expect(merged.map((entry) => Boolean(entry.superseded))).toEqual([false, false, true, true]);
    expect(questionFor(merged, 3)).toBe('text q2');
    expect([0, 1, 2].map((index) => questionFor(merged, index))).toEqual(['', '', '']);
  });

  it('asks again from the question itself when nothing ties an answer to one', () => {
    const merged = conversationMessages(response([], [
      message('q1', 'user', '2027-01-01T01:00:00Z'), message('q2', 'user', '2027-01-01T01:00:01Z'),
      message('a1', 'assistant', '2027-01-01T01:00:02Z'), message('a2', 'assistant', '2027-01-01T01:00:03Z'),
    ].map((entry) => ({ ...entry, source_untracked: true }))));
    expect(merged.map((_, index) => questionFor(merged, index))).toEqual(['text q1', 'text q2', '', '']);
  });

  it('offers nothing under a recorded answer when the message before it is not its own question', () => {
    const answer = { ...message('a', 'assistant', '2027-01-01T01:00:01Z'), superseded: true };
    const question = message('q', 'user', '2027-01-01T01:00:00Z');
    expect(questionFor([{ ...question, superseded: true }, answer], 1)).toBe('text q');
    expect(questionFor([question, answer], 1)).toBe('');
    expect(questionFor([{ ...question, superseded: true, source_untracked: true }, answer], 1)).toBe('');
    expect(questionFor([answer, answer], 1)).toBe('');
    expect(questionFor([answer], 0)).toBe('');
  });
});

it('recognizes a changed source and words the note for what was asked', () => {
  expect(isSourceChanged({ error: 'source_changed', message: 'Ask again', code: 409 })).toBe(true);
  expect(isSourceChanged({ error: 'transcription_not_ready', message: '', code: 409 })).toBe(false);
  expect(isSourceChanged(new Error('offline'))).toBe(false);
  const answer = message('a', 'assistant', '2027-01-01T01:00:00Z');
  expect(supersededNote('audio', answer)).toContain('This recording’s transcript changed');
  // A deleted recording did not "change", so the note covers both.
  expect(supersededNote('collection', answer)).toBe('A recording in this collection was changed or deleted since this answer.');
  // Without a record the server cannot tell, so the note claims neither.
  const untracked = supersededNote('collection', { ...answer, source_untracked: true });
  expect(untracked).toContain('saved before Media Tools tracked transcript changes');
  expect(untracked).not.toMatch(/was changed|deleted/);
});
