// @vitest-environment jsdom
import { act, createElement } from 'react';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createTestDom, type TestDomHandle } from '../lib/testDom';
import { ChatPanel } from './ChatPanel';

const apiMocks = vi.hoisted(() => ({
  getChat: vi.fn(),
  sendChatMessage: vi.fn(),
  getErrorMessage: vi.fn((err: unknown) => (err as { message?: string }).message ?? String(err)),
}));
vi.mock('../lib/api', () => apiMocks);
vi.mock('../contexts/useAuthContext', () => ({ useAuthContext: () => ({ user: { id: 'user-1' } }) }));
vi.mock('../contexts/useAIProcessingConsent', () => ({
  useAIProcessingConsent: () => ({ requestConsent: vi.fn().mockResolvedValue(true) }),
}));
vi.mock('./AIContentReportButton', () => ({ AIContentReportButton: () => null }));

const NOTE = 'This recording’s transcript changed since this answer.';
const DRAFT_KEY = 'media-tools:chat-draft:user-1:audio:rec';
const turn = (id: string, question: string, answer: string, at: string) => [
  { id: `${id}-q`, role: 'user', content: question, created_at: `${at}.000Z` },
  { id: `${id}-a`, role: 'assistant', content: answer, created_at: `${at}.500Z`, citations: [{ segment_id: `${id}-s`, item_type: 'audio', item_id: 'rec', start_ms: 5000 }] },
];
const oldTurn = turn('old', 'When do we ship?', 'Monday.', '2027-01-01T01:00:00')
  .map((message) => ({ ...message, citations: [] }));
const newTurn = turn('new', 'When do we ship?', 'Friday.', '2027-01-01T02:00:00');

describe('ChatPanel when the transcript changes (#151)', () => {
  let dom: TestDomHandle;
  const button = (name: string) => Array.from(dom.container.querySelectorAll('button')).find((b) => b.textContent === name);
  const count = (text: string) => dom.container.textContent!.split(text).length - 1;
  const render = (props: Partial<Parameters<typeof ChatPanel>[0]> = {}) => dom.render(createElement(MemoryRouter, null,
    createElement(ChatPanel, { itemId: 'rec', itemType: 'audio', placeholder: 'Ask', ...props })));

  beforeEach(() => {
    dom = createTestDom();
    HTMLElement.prototype.scrollTo = vi.fn();
    sessionStorage.clear();
    vi.resetAllMocks();
    apiMocks.getErrorMessage.mockImplementation((err: unknown) => (err as { message?: string }).message ?? String(err));
  });
  afterEach(() => dom.cleanup());

  it('keeps the old answer, says the transcript changed and asks again in one tap', async () => {
    sessionStorage.setItem(DRAFT_KEY, 'an unfinished thought');
    apiMocks.getChat
      .mockResolvedValueOnce({ messages: [], superseded_messages: oldTurn })
      .mockResolvedValueOnce({ messages: newTurn, superseded_messages: oldTurn });
    apiMocks.sendChatMessage.mockResolvedValueOnce({ messages: newTurn });
    await render();
    expect(dom.container.textContent).toContain('Monday.');
    expect(count(NOTE)).toBe(1);

    await act(async () => { button('Ask again')!.click(); });
    expect(apiMocks.sendChatMessage).toHaveBeenCalledExactlyOnceWith('audio', 'rec', 'When do we ship?');
    expect(dom.container.textContent).toContain('Friday.');
    // Only the old answer carries the note, and the draft is untouched.
    expect(count(NOTE)).toBe(1);
    expect(dom.container.querySelector('textarea')!.value).toBe('an unfinished thought');
  });

  it('marks only the kept turn and asks again from its question once a recording has both', async () => {
    sessionStorage.setItem(DRAFT_KEY, 'an unfinished thought');
    const current = turn('new', 'Who owns the launch?', 'Ana.', '2027-01-01T02:00:00');
    apiMocks.getChat.mockResolvedValue({ messages: current, superseded_messages: oldTurn });
    apiMocks.sendChatMessage.mockResolvedValueOnce({ messages: newTurn });
    await render();
    const rows = Array.from(dom.container.querySelectorAll('li'));
    expect(rows.map((row) => row.querySelector('p')!.textContent)).toEqual(['When do we ship?', 'Monday.', 'Who owns the launch?', 'Ana.']);
    expect(rows.map((row) => row.textContent!.includes(NOTE))).toEqual([false, true, false, false]);
    expect(rows.map((row) => row.textContent!.includes('Ask again'))).toEqual([true, false, false, false]);

    await act(async () => { rows[0].querySelector('button')!.click(); });
    expect(apiMocks.sendChatMessage).toHaveBeenCalledExactlyOnceWith('audio', 'rec', 'When do we ship?');
    expect(dom.container.querySelector('textarea')!.value).toBe('an unfinished thought');
  });

  it('shows no note on answers from the current transcript', async () => {
    apiMocks.getChat.mockResolvedValueOnce({ messages: newTurn });
    await render();
    expect(dom.container.textContent).toContain('Friday.');
    expect(count(NOTE)).toBe(0);
    expect(button('Ask again')).toBeUndefined();
  });

  it('recovers in one tap when the source changes while answering', async () => {
    sessionStorage.setItem(DRAFT_KEY, 'Who owns the launch?');
    const onSourceChanged = vi.fn();
    apiMocks.getChat
      .mockResolvedValueOnce({ messages: turn('old', 'When do we ship?', 'Monday.', '2027-01-01T01:00:00') })
      .mockResolvedValueOnce({ messages: [], superseded_messages: oldTurn })
      .mockResolvedValueOnce({ messages: turn('fresh', 'Who owns the launch?', 'Ana.', '2027-01-01T03:00:00'), superseded_messages: oldTurn });
    apiMocks.sendChatMessage
      .mockRejectedValueOnce({ error: 'source_changed', message: 'This recording’s transcript changed while your question was being answered.', code: 409 })
      .mockResolvedValueOnce({ messages: turn('fresh', 'Who owns the launch?', 'Ana.', '2027-01-01T03:00:00') });
    await render({ onSourceChanged });
    expect(count(NOTE)).toBe(0);

    await act(async () => { dom.container.querySelector<HTMLButtonElement>('button[aria-label="Send"]')!.click(); });
    expect(onSourceChanged).toHaveBeenCalledTimes(1);
    expect(dom.container.querySelector('[role="alert"]')!.textContent).toContain('changed while your question was being answered');
    // The earlier answer is now marked too, and the question is still there.
    expect(count(NOTE)).toBe(1);
    expect(dom.container.querySelector('textarea')!.value).toBe('Who owns the launch?');

    await act(async () => { dom.container.querySelector<HTMLButtonElement>('[role="alert"] button')!.click(); });
    expect(apiMocks.sendChatMessage).toHaveBeenLastCalledWith('audio', 'rec', 'Who owns the launch?');
    expect(dom.container.textContent).toContain('Ana.');
    expect(dom.container.querySelector('[role="alert"]')).toBeNull();
    expect(dom.container.querySelector('textarea')!.value).toBe('');
  });

  it('keeps the question and retries in one tap when AI credits run out', async () => {
    sessionStorage.setItem(DRAFT_KEY, 'Who owns the launch?');
    const message = "Media Tools has run out of AI credits, so it can't answer questions right now. Your saved work is safe. Once credits are added, ask again.";
    const answered = turn('fresh', 'Who owns the launch?', 'Ana.', '2027-01-01T03:00:00');
    apiMocks.getChat.mockResolvedValueOnce({ messages: newTurn }).mockResolvedValueOnce({ messages: [...newTurn, ...answered] });
    apiMocks.sendChatMessage
      .mockRejectedValueOnce({ error: 'provider_out_of_credits', message, code: 503 })
      .mockResolvedValueOnce({ messages: answered });
    await render();

    await act(async () => { dom.container.querySelector<HTMLButtonElement>('button[aria-label="Send"]')!.click(); });
    expect(dom.container.querySelector('[role="alert"]')!.textContent).toContain(message);
    expect(dom.container.querySelector('textarea')!.value).toBe('Who owns the launch?');
    expect(sessionStorage.getItem(DRAFT_KEY)).toBe('Who owns the launch?');
    expect(dom.container.textContent).toContain('Friday.');
    // Nothing is sent again until the person asks for it.
    expect(apiMocks.sendChatMessage).toHaveBeenCalledTimes(1);

    await act(async () => { button('Try again')!.click(); });
    expect(apiMocks.sendChatMessage).toHaveBeenLastCalledWith('audio', 'rec', 'Who owns the launch?');
    expect(dom.container.textContent).toContain('Ana.');
    expect(dom.container.querySelector('[role="alert"]')).toBeNull();
    expect(dom.container.querySelector('textarea')!.value).toBe('');
  });

  it('never leaves a replaced answer on screen unmarked, even if it arrives late', async () => {
    sessionStorage.setItem(DRAFT_KEY, 'When do we ship?');
    let answer!: (value: unknown) => void;
    let reread!: (value: unknown) => void;
    apiMocks.getChat.mockResolvedValueOnce({ messages: [] }).mockReturnValue(new Promise((resolve) => { reread = resolve; }));
    apiMocks.sendChatMessage.mockReturnValueOnce(new Promise((resolve) => { answer = resolve; }));
    await render({ sourceVersion: 'audio:rec:1' });
    await act(async () => { dom.container.querySelector<HTMLButtonElement>('button[aria-label="Send"]')!.click(); });
    // The answer was saved just before the replacement, but reaches the page
    // after it already knows about the new transcript.
    await render({ sourceVersion: 'audio:rec:2' });
    await act(async () => { answer({ messages: turn('old', 'When do we ship?', 'Monday.', '2027-01-01T01:00:00') }); });
    expect(dom.container.textContent).not.toContain('Monday.');
    await act(async () => { reread({ messages: [], superseded_messages: oldTurn }); });
    expect(count('Monday.')).toBe(1);
    expect(count(NOTE)).toBe(1);
  });

  it('does not blame a change for a collection answer without a record', async () => {
    sessionStorage.setItem('media-tools:chat-draft:user-1:collection:col', 'an unfinished thought');
    const untracked = oldTurn.map((message) => ({ ...message, source_untracked: true }));
    const replaced = turn('replaced', 'Who owns the launch?', 'Ben.', '2027-01-01T01:30:00');
    apiMocks.getChat
      .mockResolvedValueOnce({ messages: [], superseded_messages: [...untracked, ...replaced] })
      .mockResolvedValueOnce({ messages: newTurn, superseded_messages: [...untracked, ...replaced] });
    apiMocks.sendChatMessage.mockResolvedValueOnce({ messages: newTurn });
    await render({ itemId: 'col', itemType: 'collection' });
    const notes = Array.from(dom.container.querySelectorAll('[data-superseded-answer]')).map((note) => note.textContent);
    expect(notes).toHaveLength(2);
    expect(notes[0]).toContain('This answer was saved before Media Tools tracked transcript changes.');
    expect(notes[1]).toContain('Something in this collection was changed or deleted since this answer.');

    await act(async () => { button('Ask again')!.click(); });
    expect(apiMocks.sendChatMessage).toHaveBeenCalledExactlyOnceWith('collection', 'col', 'When do we ship?');
    expect(dom.container.querySelectorAll('[data-superseded-answer]')).toHaveLength(2);
    expect(dom.container.querySelector('textarea')!.value).toBe('an unfinished thought');
  });

  it('asks the right question again when two old requests were saved interleaved', async () => {
    sessionStorage.setItem('media-tools:chat-draft:user-1:collection:col', 'an unfinished thought');
    const [q1, a1] = turn('one', 'When do we ship?', 'Monday.', '2027-01-01T01:00:00');
    const [q2, a2] = turn('two', 'Who owns the launch?', 'Ben.', '2027-01-01T01:00:00');
    const interleaved = [q1, q2, a1, a2].map((message) => ({ ...message, citations: [], source_untracked: true }));
    apiMocks.getChat.mockResolvedValue({ messages: [], superseded_messages: interleaved });
    apiMocks.sendChatMessage.mockResolvedValue({ messages: newTurn });
    await render({ itemId: 'col', itemType: 'collection' });
    expect(dom.container.querySelectorAll('[data-superseded-answer]')).toHaveLength(2);
    expect(dom.container.querySelectorAll('[data-superseded-answer] button')).toHaveLength(0);

    for (const question of ['When do we ship?', 'Who owns the launch?']) {
      const row = Array.from(dom.container.querySelectorAll('li')).find((li) => li.querySelector('p')?.textContent === question)!;
      await act(async () => { row.querySelector('button')!.click(); });
      expect(apiMocks.sendChatMessage).toHaveBeenLastCalledWith('collection', 'col', question);
    }
    expect(apiMocks.sendChatMessage).toHaveBeenCalledTimes(2);
    expect(dom.container.querySelector('textarea')!.value).toBe('an unfinished thought');
  });

  it('keeps the note but waits to ask again while a retry is running', async () => {
    apiMocks.getChat.mockResolvedValueOnce({ messages: [], superseded_messages: oldTurn });
    await render({ readOnly: true });
    expect(count(NOTE)).toBe(1);
    expect(button('Ask again')).toBeUndefined();
  });

  it('offers a retry when asking again fails', async () => {
    apiMocks.getChat
      .mockResolvedValueOnce({ messages: [], superseded_messages: oldTurn })
      .mockResolvedValueOnce({ messages: newTurn, superseded_messages: oldTurn });
    apiMocks.sendChatMessage.mockRejectedValueOnce(new Error('The AI service took too long.')).mockResolvedValueOnce({ messages: newTurn });
    await render();
    await act(async () => { button('Ask again')!.click(); });
    expect(dom.container.textContent).toContain('took too long');
    await act(async () => { button('Try again')!.click(); });
    expect(dom.container.textContent).toContain('Friday.');
  });

  const deferred = () => {
    let resolve!: (value: unknown) => void;
    let reject!: (reason: unknown) => void;
    const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
    return { promise, resolve, reject };
  };
  const send = () => act(async () => { dom.container.querySelector<HTMLButtonElement>('button[aria-label="Send"]')!.click(); });
  const currentTurn = turn('old', 'When do we ship?', 'Monday.', '2027-01-01T01:00:00');

  it('marks an earlier answer when a recording changed while the collection was open', async () => {
    const read = deferred();
    sessionStorage.setItem('media-tools:chat-draft:user-1:collection:col', 'When do we ship?');
    apiMocks.getChat.mockResolvedValueOnce({ messages: currentTurn }).mockReturnValueOnce(read.promise);
    // The server already answers from the new transcript, so nothing is refused.
    apiMocks.sendChatMessage.mockResolvedValueOnce({ messages: newTurn });
    await render({ itemId: 'col', itemType: 'collection' });
    await send();
    expect(dom.container.textContent).toContain('Friday.');
    expect(dom.container.textContent).toContain('Checking earlier answers');

    await act(async () => { read.resolve({ messages: newTurn, superseded_messages: oldTurn }); });
    expect(dom.container.textContent).not.toContain('Checking earlier answers');
    expect(count('Monday.')).toBe(1);
    expect(count('Friday.')).toBe(1);
    expect(count('Something in this collection was changed or deleted since this answer.')).toBe(1);
    expect(button('Ask again')).toBeDefined();
  });

  it('shows a saved answer once when the page learns of the new transcript first', async () => {
    const answer = deferred();
    const read = deferred();
    sessionStorage.setItem(DRAFT_KEY, 'When do we ship?');
    apiMocks.getChat
      .mockResolvedValueOnce({ messages: [] })
      // This read ran before the answer was saved.
      .mockResolvedValueOnce({ messages: [] })
      .mockReturnValueOnce(read.promise);
    apiMocks.sendChatMessage.mockReturnValueOnce(answer.promise);
    await render({ sourceVersion: 'audio:rec:1' });
    await send();
    await render({ sourceVersion: 'audio:rec:2' });
    await act(async () => { answer.resolve({ messages: newTurn }); });
    await act(async () => { read.resolve({ messages: newTurn }); });
    expect(apiMocks.getChat).toHaveBeenCalledTimes(3);
    expect(count('Friday.')).toBe(1);
    expect(count(NOTE)).toBe(0);
  });

  it('does not repeat a turn that an earlier read already has', async () => {
    const answer = deferred();
    sessionStorage.setItem(DRAFT_KEY, 'When do we ship?');
    apiMocks.getChat.mockResolvedValueOnce({ messages: newTurn }).mockReturnValueOnce(new Promise(() => {}));
    apiMocks.sendChatMessage.mockReturnValueOnce(answer.promise);
    await render();
    await send();
    await act(async () => { answer.resolve({ messages: newTurn }); });
    expect(count('Friday.')).toBe(1);
  });

  it('says the answer is saved when the conversation cannot be read again', async () => {
    sessionStorage.setItem(DRAFT_KEY, 'When do we ship?');
    apiMocks.getChat
      .mockResolvedValueOnce({ messages: currentTurn })
      .mockRejectedValueOnce(new Error('offline'))
      .mockResolvedValueOnce({ messages: newTurn, superseded_messages: oldTurn });
    apiMocks.sendChatMessage.mockResolvedValueOnce({ messages: newTurn });
    await render();
    await send();
    // The new answer stays. The earlier one is unchecked, so it is not shown.
    expect(dom.container.textContent).toContain('Friday.');
    expect(dom.container.textContent).not.toContain('Monday.');
    expect(dom.container.textContent).toContain('Your question and its answer are saved');
    expect(button('Try again')).toBeUndefined();
    expect(button('Ask again')).toBeUndefined();
    expect(dom.container.querySelector('textarea')!.value).toBe('');

    await act(async () => { button('Refresh')!.click(); });
    expect(apiMocks.sendChatMessage).toHaveBeenCalledTimes(1);
    expect(dom.container.textContent).not.toContain('Your question and its answer are saved');
    expect(count('Monday.')).toBe(1);
    expect(count('Friday.')).toBe(1);
    expect(count(NOTE)).toBe(1);
  });
});
