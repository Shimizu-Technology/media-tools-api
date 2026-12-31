// @vitest-environment jsdom
import { act, createElement } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createTestDom, type TestDomHandle } from '../../lib/testDom';
import { TranscriptSection } from './TranscriptSection';

describe('TranscriptSection deterministic formatting states', () => {
  let dom: TestDomHandle;

  beforeEach(() => {
    dom = createTestDom();
  });

  afterEach(async () => {
    await dom.cleanup();
  });

  it('keeps the raw words visible and copyable when retry removes the Original option', async () => {
    const originalText = 'First sentence. Second sentence.';
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal('navigator', { clipboard: { writeText } });
    const onFormat = vi.fn();
    const render = (status: string, text: string) => dom.render(createElement(TranscriptSection, {
      title: 'Transcript', text, originalText, segments: [], onCitationClick: vi.fn(),
      formatting: { status }, onFormat,
    }));
    const button = (label: string) => Array.from(dom.container.querySelectorAll('button'))
      .find((node) => node.textContent?.trim() === label);
    await render('failed', 'First sentence.\n\nSecond sentence.');
    expect(button('Original')).toBeTruthy();
    act(() => button('Original')!.click());
    act(() => button('Try again')!.click());
    expect(onFormat).toHaveBeenCalledTimes(1);

    await render('pending', originalText);
    expect(button('Original')).toBeUndefined();
    expect(dom.container.textContent).toContain(originalText);
    await act(async () => button('Copy all')!.click());
    expect(writeText).toHaveBeenCalledWith(originalText);

    await render('completed', 'First sentence.\n\nSecond sentence.');
    expect(dom.container.textContent).toContain(originalText);
  });

  it('retires obsolete wait-a-month message on legacy skipped items and offers explicit retry', async () => {
    const onFormat = vi.fn();
    await dom.render(
      createElement(TranscriptSection, {
        title: 'Transcript',
        text: 'Exact raw spoken words stay readable.',
        originalText: 'Exact raw spoken words stay readable.',
        segments: [
          { id: 'seg-1', item_type: 'audio', item_id: 'a1', ordinal: 0, start_ms: 0, end_ms: 3000, text: 'Exact raw spoken words stay readable.', created_at: '2026-12-31T00:00:00Z' },
        ],
        onCitationClick: vi.fn(),
        formatting: {
          status: 'skipped',
          error: 'Skipped: monthly AI limit reached; try again next month. The original transcript is available.',
        },
        onFormat,
        preferTimestamps: true,
      }),
    );

    const text = dom.container.textContent || '';
    expect(text).not.toMatch(/next month/i);
    expect(text).toContain('without using your AI allowance');
    expect(text).toContain('Exact raw spoken words stay readable.');

    const retryButton = Array.from(dom.container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('Tidy into paragraphs'),
    );
    expect(retryButton).toBeTruthy();
    expect(retryButton?.className).toContain('min-h-11');

    act(() => {
      retryButton?.click();
    });
    expect(onFormat).toHaveBeenCalledTimes(1);
  });

  it('retains raw transcript words and offers retry on formatting failure', async () => {
    const onFormat = vi.fn();
    await dom.render(
      createElement(TranscriptSection, {
        title: 'Transcript',
        text: 'Original speech preserved after failure.',
        originalText: 'Original speech preserved after failure.',
        segments: [],
        onCitationClick: vi.fn(),
        formatting: {
          status: 'failed',
          error: 'Paragraph layout could not finish. The original transcript is still available.',
        },
        onFormat,
      }),
    );

    const text = dom.container.textContent || '';
    expect(text).toContain('Original speech preserved after failure.');
    expect(text).toContain('Paragraph layout could not finish.');

    const retryButton = Array.from(dom.container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes('Try again'),
    );
    expect(retryButton).toBeTruthy();
    act(() => {
      retryButton?.click();
    });
    expect(onFormat).toHaveBeenCalledTimes(1);
  });

  it('explains local server paragraph layout while pending without claiming AI provider transfer', async () => {
    await dom.render(
      createElement(TranscriptSection, {
        title: 'Transcript',
        text: 'Words already here while paragraphs lay out.',
        segments: [],
        onCitationClick: vi.fn(),
        formatting: { status: 'pending' },
      }),
    );

    const text = dom.container.textContent || '';
    expect(text).toContain('on our server without sending text to an AI provider');
    expect(text).toContain('Words already here while paragraphs lay out.');
  });
});
