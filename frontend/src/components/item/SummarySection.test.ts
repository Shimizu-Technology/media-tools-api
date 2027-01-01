// @vitest-environment jsdom
import { act, createElement } from 'react';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createTestDom, type TestDomHandle } from '../../lib/testDom';
import { SummarySection, type SummaryView } from './SummarySection';
import { ChatPanel } from '../ChatPanel';

const apiMocks = vi.hoisted(() => ({
  getChat: vi.fn(),
  sendChatMessage: vi.fn(),
  getErrorMessage: vi.fn((err: unknown) => (err instanceof Error ? err.message : String(err))),
  getSummaryErrorMessage: vi.fn((msg?: string) => msg?.trim() || "We couldn't generate the AI summary. Please try again."),
}));

vi.mock('../../lib/api', () => apiMocks);
vi.mock('../../contexts/useAuthContext', () => ({
  useAuthContext: () => ({ user: { id: 'user-1' } }),
}));
vi.mock('../../contexts/useAIProcessingConsent', () => ({
  useAIProcessingConsent: () => ({ requestConsent: vi.fn().mockResolvedValue(true) }),
}));
vi.mock('../AIContentReportButton', () => ({
  AIContentReportButton: () => null,
}));

describe('SummarySection and ChatPanel availability states (UX-02, UX-05)', () => {
  let dom: TestDomHandle;

  beforeEach(() => {
    dom = createTestDom();
    HTMLElement.prototype.scrollTo = vi.fn();
    sessionStorage.clear();
    vi.clearAllMocks();
  });

  afterEach(async () => {
    await dom.cleanup();
  });

  it('shows plain-language unavailable summary error, keeps prior summary, and offers one-step retry action', async () => {
    const onSummarize = vi.fn();
    const summary: SummaryView = {
      status: 'failed',
      text: 'Earlier valid summary text.',
      keyPoints: ['Ship Friday'],
      actionItems: [],
      decisions: [],
      errorMessage: 'AI summaries and answers are unavailable. You can still access saved work and try again when AI processing is restored.',
    };

    await dom.render(
      createElement(SummarySection, {
        summary,
        onSummarize,
        busy: false,
        onCitationClick: vi.fn(),
        canSummarize: true,
      }),
    );

    const text = dom.container.textContent ?? '';
    expect(text).toContain('AI summaries and answers are unavailable.');
    expect(text).toContain('The earlier summary is below.');
    expect(text).toContain('Earlier valid summary text.');
    const retry = Array.from(dom.container.querySelectorAll('button')).find((b) => b.textContent?.includes('Try again'));
    expect(retry).toBeTruthy();
    await act(async () => { retry?.click(); });
    expect(onSummarize).toHaveBeenCalledTimes(1);
  });

  it('renders skipped summary state with plain-language reason and Summarize action', async () => {
    const onSummarize = vi.fn();
    const summary: SummaryView = {
      status: 'skipped',
      text: '',
      keyPoints: [],
      actionItems: [],
      decisions: [],
      errorMessage: 'Automatic summaries are disabled',
    };

    await dom.render(
      createElement(SummarySection, {
        summary,
        onSummarize,
        busy: false,
        onCitationClick: vi.fn(),
        automaticSummaries: false,
        canSummarize: true,
      }),
    );

    expect(dom.container.textContent).toContain('Automatic summaries are disabled');
    const button = Array.from(dom.container.querySelectorAll('button')).find((b) => b.textContent?.includes('Summarize'));
    expect(button).toBeTruthy();
    await act(async () => { button?.click(); });
    expect(onSummarize).toHaveBeenCalledTimes(1);
  });

  it('keeps a late load retry out of the next collection', async () => {
    const panel = (itemId: string) => createElement(MemoryRouter, null,
      createElement(ChatPanel, { itemId, itemType: 'collection', placeholder: 'Ask a question' }));
    let finish!: (value: unknown) => void;
    apiMocks.getChat
      .mockRejectedValueOnce(new Error('Offline'))
      .mockReturnValueOnce(new Promise((resolve) => { finish = resolve; }))
      .mockResolvedValueOnce({ messages: [{ id: 'b', role: 'user', content: 'Second collection' }] });

    await dom.render(panel('a'));
    const retry = Array.from(dom.container.querySelectorAll('button')).find((b) => b.textContent === 'Try again');
    expect(retry).toBeTruthy();
    await act(async () => { retry?.click(); });
    await dom.render(panel('b'));
    await act(async () => { finish({ messages: [{ id: 'a', role: 'user', content: 'First collection' }] }); });
    expect(dom.container.textContent).toContain('Second collection');
    expect(dom.container.textContent).not.toContain('First collection');
  });

  it('requires a successful history retry before sending a draft', async () => {
    apiMocks.getChat.mockRejectedValueOnce(new Error('Offline'))
      .mockResolvedValueOnce({ messages: [{ id: 'prior', role: 'user', content: 'First question' }] })
      // Read again once the question is saved.
      .mockResolvedValueOnce({ messages: [
        { id: 'prior', role: 'user', content: 'First question' }, { id: 'new', role: 'user', content: 'New question' },
      ] });
    apiMocks.sendChatMessage.mockResolvedValueOnce({ messages: [{ id: 'new', role: 'user', content: 'New question' }] });
    sessionStorage.setItem('media-tools:chat-draft:user-1:audio:pending', 'New question');
    await dom.render(createElement(MemoryRouter, null,
      createElement(ChatPanel, { itemId: 'pending', itemType: 'audio', placeholder: 'Ask' })));
    const send = dom.container.querySelector<HTMLButtonElement>('button[aria-label="Send"]')!;
    const input = dom.container.querySelector('textarea')!;
    expect(send.disabled).toBe(true);
    await act(async () => {
      input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    });
    expect(apiMocks.sendChatMessage).not.toHaveBeenCalled();
    expect(input.value).toBe('New question');
    const retry = Array.from(dom.container.querySelectorAll('button')).find((b) => b.textContent === 'Try again');
    await act(async () => { retry!.click(); });
    expect(send.disabled).toBe(false);
    await act(async () => { send.click(); });
    expect(apiMocks.sendChatMessage).toHaveBeenCalledTimes(1);
    expect(dom.container.textContent).toContain('First question');
    expect(dom.container.textContent?.match(/New question/g)).toHaveLength(1);
    expect(input.value).toBe('');
  });

  it('preserves chat draft across send failure and offers Try again on chat load error', async () => {
    apiMocks.getChat.mockRejectedValueOnce(new Error('Could not load conversation.'));
    apiMocks.getChat.mockResolvedValueOnce({ session: { id: 's1' }, messages: [] });
    apiMocks.sendChatMessage.mockRejectedValueOnce(
      new Error('AI summaries and answers are unavailable. You can still access saved work and try again when AI processing is restored.'),
    );

    await dom.render(
      createElement(
        MemoryRouter,
        null,
        createElement(ChatPanel, {
          itemId: 'audio-1',
          itemType: 'audio',
          placeholder: 'Ask about this recording',
        }),
      ),
    );

    await act(async () => { await Promise.resolve(); });
    expect(dom.container.textContent).toContain('Could not load conversation.');
    const retryLoad = Array.from(dom.container.querySelectorAll('button')).find((b) => b.textContent?.includes('Try again'));
    expect(retryLoad).toBeTruthy();

    await act(async () => {
      retryLoad?.click();
      await Promise.resolve();
    });
    expect(dom.container.textContent).toContain('Ask anything about this.');

    const textarea = dom.container.querySelector('textarea') as HTMLTextAreaElement;
    expect(textarea).toBeTruthy();
    await act(async () => {
      const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')?.set;
      setter?.call(textarea, 'What was decided?');
      textarea.dispatchEvent(new Event('input', { bubbles: true }));
    });
    expect(sessionStorage.getItem('media-tools:chat-draft:user-1:audio:audio-1')).toBe('What was decided?');

    const form = dom.container.querySelector('form') as HTMLFormElement;
    await act(async () => {
      form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await Promise.resolve();
    });

    expect(dom.container.textContent).toContain('AI summaries and answers are unavailable.');
    // Draft stays preserved after unavailable error so the user can retry in 1 tap.
    expect(textarea.value).toBe('What was decided?');
    expect(sessionStorage.getItem('media-tools:chat-draft:user-1:audio:audio-1')).toBe('What was decided?');
  });
});
