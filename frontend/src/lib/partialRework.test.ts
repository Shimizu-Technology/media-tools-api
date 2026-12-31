import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it } from 'vitest';
import { getExportErrorMessage } from './api';
import { clampSeekTarget, formatAudioPlaybackError } from './audioSeek';
import { notifyLibraryActivityChanged } from './libraryActivityEvents';
import { clearLibraryPageCache, getCachedLibraryPage, hasCachedLibraryPage, setCachedLibraryPage } from './libraryPageCache';
import { Notice } from '../components/ui/Field';
import { SummarySection } from '../components/item/SummarySection';

describe('export error sanitization', () => {
  it('uses safe server messages and falls back to actionable defaults', () => {
    expect(getExportErrorMessage('Markdown export is temporarily unavailable while the transcript is updating.', 409))
      .toBe('Markdown export is temporarily unavailable while the transcript is updating.');

    expect(getExportErrorMessage('', 500)).toContain('Please try again');
    expect(getExportErrorMessage('<html><body>502 Bad Gateway</body></html>', 502)).toContain('Please try again');
    expect(getExportErrorMessage('pq: relation does not exist', 500)).toContain('Please try again');
    expect(getExportErrorMessage(undefined, 403)).toContain('Sign in again');
    expect(getExportErrorMessage(undefined, 404)).toContain('Reload the page');
    expect(getExportErrorMessage(undefined, 429)).toContain('Wait a moment');
  });
});

describe('audio pre-metadata seek and playback errors', () => {
  it('clamps seek targets safely when duration is known and preserves targets when duration is missing', () => {
    expect(clampSeekTarget(75, 0)).toBe(75);
    expect(clampSeekTarget(75, undefined)).toBe(75);
    expect(clampSeekTarget(75, 60)).toBe(60);
    expect(clampSeekTarget(-5, 60)).toBe(0);
  });

  it('formats playback errors clearly and ignores AbortError', () => {
    expect(formatAudioPlaybackError({ name: 'AbortError' })).toBeNull();
    expect(formatAudioPlaybackError({ name: 'NotAllowedError' }, 75)).toContain('1:15');
    expect(formatAudioPlaybackError(new Error('decode failed'))).toContain('could not be played');
  });
});

describe('library page cache invalidation', () => {
  it('clears cached library pages on explicit rename invalidation and activity notifications', () => {
    const key = 'user-1?page=1';
    setCachedLibraryPage(key, { rows: [], total: 1, totalPages: 1 });
    expect(hasCachedLibraryPage(key)).toBe(true);
    expect(getCachedLibraryPage(key)?.total).toBe(1);

    clearLibraryPageCache();
    expect(hasCachedLibraryPage(key)).toBe(false);

    setCachedLibraryPage(key, { rows: [], total: 2, totalPages: 1 });
    notifyLibraryActivityChanged();
    expect(hasCachedLibraryPage(key)).toBe(false);
  });
});

describe('shared warning notice semantics (UI-02)', () => {
  it('renders warning Notice with role="status" and warning surface styling', () => {
    const html = renderToStaticMarkup(createElement(Notice, { tone: 'warning', children: 'Partial warning' }));
    expect(html).toContain('role="status"');
    expect(html).toContain('bg-warning-surface');
    expect(html).toContain('Partial warning');
  });

  it('renders SummarySection partial warning with shared role="status" styling', () => {
    const html = renderToStaticMarkup(
      createElement(SummarySection, {
        summary: {
          status: 'completed',
          text: 'Summary body',
          keyPoints: [],
          actionItems: [],
          decisions: [],
        },
        onSummarize: () => undefined,
        busy: false,
        onCitationClick: () => undefined,
        isPartialTranscript: true,
      }),
    );
    expect(html).toContain('role="status"');
    expect(html).toContain('bg-warning-surface');
    expect(html).toContain('This summary is based on a partial transcript.');
  });
});
