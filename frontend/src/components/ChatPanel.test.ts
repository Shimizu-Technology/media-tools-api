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
    apiMocks.getChat.mockResolvedValueOnce({ messages: [], superseded_messages: oldTurn });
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
      .mockResolvedValueOnce({ messages: [], superseded_messages: oldTurn });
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

  it('never leaves a replaced answer on screen unmarked, even if it arrives late', async () => {
    sessionStorage.setItem(DRAFT_KEY, 'When do we ship?');
    let answer!: (value: unknown) => void;
    let reread!: (value: unknown) => void;
    apiMocks.getChat.mockResolvedValueOnce({ messages: [] }).mockReturnValueOnce(new Promise((resolve) => { reread = resolve; }));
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

  it('keeps the note but waits to ask again while a retry is running', async () => {
    apiMocks.getChat.mockResolvedValueOnce({ messages: [], superseded_messages: oldTurn });
    await render({ readOnly: true });
    expect(count(NOTE)).toBe(1);
    expect(button('Ask again')).toBeUndefined();
  });

  it('offers a retry when asking again fails', async () => {
    apiMocks.getChat.mockResolvedValueOnce({ messages: [], superseded_messages: oldTurn });
    apiMocks.sendChatMessage.mockRejectedValueOnce(new Error('The AI service took too long.')).mockResolvedValueOnce({ messages: newTurn });
    await render();
    await act(async () => { button('Ask again')!.click(); });
    expect(dom.container.textContent).toContain('took too long');
    await act(async () => { button('Try again')!.click(); });
    expect(dom.container.textContent).toContain('Friday.');
  });
});
