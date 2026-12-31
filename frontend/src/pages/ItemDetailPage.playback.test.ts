// @vitest-environment jsdom
import { act, createElement, useEffect } from 'react';
import { MemoryRouter, Route, Routes, useLocation, useNavigate } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { AudioTranscription } from '../lib/api';
import { createTestDom, type TestDomHandle } from '../lib/testDom';

const apiMocks = vi.hoisted(() => ({
  getAudioTranscription: vi.fn(),
  getAudioPlaybackUrl: vi.fn(),
  getMediaSegments: vi.fn(),
  getLibraryPreferences: vi.fn(),
  getProcessingPreferences: vi.fn(),
  getTranscript: vi.fn(),
  getPDFExtraction: vi.fn(),
  getSummaries: vi.fn(),
  getSummaryErrorMessage: (message: string) => message,
  getErrorMessage: vi.fn((err: unknown) => (err instanceof Error ? err.message : String(err))),
}));

vi.mock('../lib/api', () => apiMocks);
vi.mock('../contexts/useAIProcessingConsent', () => ({
  useAIProcessingConsent: () => ({ requestConsent: vi.fn().mockResolvedValue(true) }),
}));
vi.mock('../components/ChatPanel', () => ({
  ChatPanel: () => null,
}));
vi.mock('../components/AddToCollectionModal', () => ({
  AddToCollectionModal: () => null,
}));

import { ItemDetailPage } from './ItemDetailPage';

function makeAudio(overrides: Partial<AudioTranscription> = {}): AudioTranscription {
  return {
    id: 'audio-a',
    filename: 'rec.m4a',
    original_name: 'Recording A',
    audio_s3_key: 'audio/a.m4a',
    audio_s3_status: 'uploaded',
    duration: 120,
    language: 'en',
    transcript_text: 'Some spoken words.',
    formatted_transcript_text: '',
    formatting_status: 'none',
    word_count: 3,
    status: 'completed',
    content_type: 'general',
    key_points: [],
    action_items: [],
    decisions: [],
    summary_length: 'medium',
    summary_status: 'none',
    created_at: '2026-12-31T00:00:00Z',
    ...overrides,
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

let dom: TestDomHandle | null = null;

beforeEach(() => {
  vi.clearAllMocks();
  apiMocks.getMediaSegments.mockResolvedValue([]);
  apiMocks.getLibraryPreferences.mockResolvedValue({ favorite: false, archived: false, tags: [] });
  apiMocks.getProcessingPreferences.mockResolvedValue({ automatic_summaries: false });
});

afterEach(async () => {
  if (dom) {
    await dom.cleanup();
    dom = null;
  }
});

describe('ItemDetailPage audio playback route-switch and recovery regressions', () => {
  it('gates render/fetch to current item on A -> B route switch, avoids duplicate fetch for B, and preserves ?t= deep link', async () => {
    dom = createTestDom();
    const audioA = makeAudio({ id: 'audio-a', original_name: 'Recording A', audio_s3_key: 'audio/a.m4a' });
    const audioB = makeAudio({ id: 'audio-b', original_name: 'Recording B', audio_s3_key: 'audio/b.m4a' });
    const loadB = deferred<AudioTranscription>();
    const urlB = deferred<{ url: string }>();

    apiMocks.getAudioTranscription.mockImplementation((id: string) => {
      if (id === 'audio-a') return Promise.resolve(audioA);
      if (id === 'audio-b') return loadB.promise;
      return Promise.reject(new Error(`unexpected id ${id}`));
    });
    apiMocks.getAudioPlaybackUrl.mockImplementation((id: string) => {
      if (id === 'audio-a') return Promise.resolve({ url: 'https://example.test/a.m4a' });
      if (id === 'audio-b') return urlB.promise;
      return Promise.reject(new Error(`unexpected id ${id}`));
    });

    let go!: (to: string) => void;
    let currentLocation = '';
    function Harness() {
      const navigate = useNavigate();
      const loc = useLocation();
      useEffect(() => {
        go = (to: string) => navigate(to);
      }, [navigate]);
      useEffect(() => {
        currentLocation = `${loc.pathname}${loc.search}`;
      }, [loc.pathname, loc.search]);
      return createElement(
        Routes,
        null,
        createElement(Route, { path: '/app/items/:itemType/:itemId', element: createElement(ItemDetailPage) }),
      );
    }

    await dom.render(
      createElement(MemoryRouter, { initialEntries: ['/app/items/audio/audio-a'] }, createElement(Harness)),
    );

    expect(dom.container.textContent).toContain('Recording A');
    expect(apiMocks.getAudioPlaybackUrl).toHaveBeenCalledTimes(1);
    expect(apiMocks.getAudioPlaybackUrl).toHaveBeenCalledWith('audio-a');

    // Switch from A to B with ?t=45 while item B is still loading
    await act(async () => {
      go('/app/items/audio/audio-b?t=45');
    });

    // Must NOT use stale item A to fetch B's playback URL or consume ?t=45
    expect(dom.container.textContent).not.toContain('Recording A');
    expect(apiMocks.getAudioPlaybackUrl).toHaveBeenCalledTimes(1);
    expect(currentLocation).toBe('/app/items/audio/audio-b?t=45');

    // Item B loads -> fetches playback URL for B exactly ONCE, ?t=45 still waits
    await act(async () => { loadB.resolve(audioB); });
    expect(dom.container.textContent).toContain('Recording B');
    expect(apiMocks.getAudioPlaybackUrl).toHaveBeenCalledTimes(2);
    expect(apiMocks.getAudioPlaybackUrl).toHaveBeenLastCalledWith('audio-b');
    expect(currentLocation).toBe('/app/items/audio/audio-b?t=45');

    // B's playback URL arrives -> player mounts and ?t=45 is consumed and landed
    await act(async () => { urlB.resolve({ url: 'https://example.test/b.m4a' }); });

    const audioEl = dom.container.querySelector('audio');
    expect(audioEl).not.toBeNull();
    expect(audioEl?.src).toBe('https://example.test/b.m4a');
    await act(async () => {
      audioEl!.dispatchEvent(new Event('loadedmetadata'));
    });
    expect(audioEl?.currentTime).toBe(45);
    expect(dom.play).toHaveBeenCalledTimes(1);
    expect(currentLocation).toBe('/app/items/audio/audio-b');
    expect(apiMocks.getAudioPlaybackUrl).toHaveBeenCalledTimes(2);
  });

  it('ignores late replies from A after switching to B so B stays rendered and playable', async () => {
    dom = createTestDom();
    const audioA = makeAudio({ id: 'audio-a', original_name: 'Recording A' });
    const audioB = makeAudio({ id: 'audio-b', original_name: 'Recording B' });
    const loadA = deferred<AudioTranscription>();
    const urlA = deferred<{ url: string }>();

    apiMocks.getAudioTranscription.mockImplementation((id: string) => {
      if (id === 'audio-a') return loadA.promise;
      if (id === 'audio-b') return Promise.resolve(audioB);
      return Promise.reject(new Error(`unexpected id ${id}`));
    });
    apiMocks.getAudioPlaybackUrl.mockImplementation((id: string) => {
      if (id === 'audio-a') return urlA.promise;
      if (id === 'audio-b') return Promise.resolve({ url: 'https://example.test/b.m4a' });
      return Promise.reject(new Error(`unexpected id ${id}`));
    });

    let go!: (to: string) => void;
    function Harness() {
      const navigate = useNavigate();
      useEffect(() => {
        go = (to: string) => navigate(to);
      }, [navigate]);
      return createElement(
        Routes,
        null,
        createElement(Route, { path: '/app/items/:itemType/:itemId', element: createElement(ItemDetailPage) }),
      );
    }

    await dom.render(
      createElement(MemoryRouter, { initialEntries: ['/app/items/audio/audio-a'] }, createElement(Harness)),
    );

    // Resolve A's item so A's playback URL request starts, then switch to B while urlA is still pending
    await act(async () => { loadA.resolve(audioA); });
    expect(apiMocks.getAudioPlaybackUrl).toHaveBeenCalledWith('audio-a');

    // Returning to A while it loads must also isolate a late item response.
    const lateLoadA = deferred<AudioTranscription>();
    apiMocks.getAudioTranscription.mockImplementation((id: string) => {
      if (id === 'audio-a') return lateLoadA.promise;
      if (id === 'audio-b') return Promise.resolve(audioB);
      return Promise.reject(new Error(`unexpected id ${id}`));
    });

    await act(async () => {
      go('/app/items/audio/audio-b');
    });

    expect(dom.container.textContent).toContain('Recording B');
    expect(dom.container.querySelector('audio')?.src).toBe('https://example.test/b.m4a');

    await act(async () => { urlA.resolve({ url: 'https://example.test/a-late.m4a' }); });
    expect(dom.container.querySelector('audio')?.src).toBe('https://example.test/b.m4a');
    await act(async () => { go('/app/items/audio/audio-a'); });
    expect(apiMocks.getAudioTranscription).toHaveBeenLastCalledWith('audio-a');
    expect(dom.container.querySelector('audio')).toBeNull();
    await act(async () => { go('/app/items/audio/audio-b'); });
    await act(async () => { lateLoadA.resolve(audioA); });

    expect(dom.container.textContent).toContain('Recording B');
    expect(dom.container.querySelector('audio')?.src).toBe('https://example.test/b.m4a');
  });

  it('treats pre-019 terminal pending-storage recordings as unavailable and skips ?t= without stalling', async () => {
    dom = createTestDom();
    const pre019 = makeAudio({
      id: 'audio-legacy',
      original_name: 'Legacy Pre-019 Recording',
      status: 'completed',
      audio_s3_status: 'pending',
      audio_s3_key: '',
      omitted_ranges: [{ start: 10, end: 25 }],
      quality_warning: 'Part of this recording could not be transcribed.',
    });

    apiMocks.getAudioTranscription.mockResolvedValue(pre019);

    let currentLocation = '';
    function Harness() {
      const loc = useLocation();
      useEffect(() => {
        currentLocation = `${loc.pathname}${loc.search}`;
      }, [loc.pathname, loc.search]);
      return createElement(
        Routes,
        null,
        createElement(Route, { path: '/app/items/:itemType/:itemId', element: createElement(ItemDetailPage) }),
      );
    }

    await dom.render(
      createElement(MemoryRouter, { initialEntries: ['/app/items/audio/audio-legacy?t=15'] }, createElement(Harness)),
    );

    expect(apiMocks.getAudioPlaybackUrl).not.toHaveBeenCalled();
    expect(dom.container.textContent).toContain('Audio playback is unavailable');
    expect(dom.container.textContent).not.toContain('Loading saved audio');
    expect(currentLocation).toBe('/app/items/audio/audio-legacy');
  });

  it('transitions parent PartialCoverageBanner to unavailable when expired-URL refresh fails', async () => {
    dom = createTestDom();
    const partialAudio = makeAudio({
      id: 'audio-partial',
      original_name: 'Partial Meeting',
      omitted_ranges: [{ start: 10, end: 25 }],
      quality_warning: 'Missing range 0:10-0:25.',
    });

    apiMocks.getAudioTranscription.mockResolvedValue(partialAudio);
    apiMocks.getAudioPlaybackUrl
      .mockResolvedValueOnce({ url: 'https://example.test/expired.m4a' })
      .mockRejectedValueOnce(new Error('storage_unavailable'));

    await dom.render(
      createElement(
        MemoryRouter,
        { initialEntries: ['/app/items/audio/audio-partial'] },
        createElement(
          Routes,
          null,
          createElement(Route, { path: '/app/items/:itemType/:itemId', element: createElement(ItemDetailPage) }),
        ),
      ),
    );

    const audioEl = dom.container.querySelector('audio')!;
    expect(audioEl).not.toBeNull();
    expect(dom.container.textContent).toContain('Select a missing section to listen');

    // Playback errors -> refresh fails -> parent transitions to unavailable
    await act(async () => {
      audioEl.dispatchEvent(new Event('error'));
    });

    expect(apiMocks.getAudioPlaybackUrl).toHaveBeenCalledTimes(2);
    expect(dom.container.textContent).toContain('Audio playback is unavailable');
    expect(dom.container.textContent).not.toContain('Select a missing section to listen');

    await act(async () => { audioEl.dispatchEvent(new Event('loadedmetadata')); });
    expect(dom.container.textContent).toContain('Audio playback is unavailable');
    await act(async () => { audioEl.dispatchEvent(new Event('playing')); });
    expect(dom.container.textContent).not.toContain('Audio playback is unavailable');
    expect(dom.container.textContent).toContain('Select a missing section to listen');
    expect(apiMocks.getAudioPlaybackUrl).toHaveBeenCalledTimes(2);
  });
});

it('shows a saved video result when a legacy retry fails on the same row', async () => {
  dom = createTestDom();
  apiMocks.getTranscript.mockResolvedValueOnce({
    id: 'video', status: 'completed', transcript_text: 'Source', title: 'Video',
    duration: 45, created_at: '2026-12-31T00:00:00Z',
  });
  apiMocks.getSummaries.mockResolvedValueOnce([{
    id: 'prior', status: 'failed', summary_text: 'Previous result', key_points: [],
    error_message: 'AI summaries and answers are unavailable.',
  }]);
  await dom.render(createElement(MemoryRouter, { initialEntries: ['/app/items/transcript/video'] },
    createElement(Routes, null, createElement(Route, {
      path: '/app/items/:itemType/:itemId', element: createElement(ItemDetailPage),
    }))));
  expect(dom.container.textContent).toContain('AI summaries and answers are unavailable.');
  expect(dom.container.textContent).toContain('Previous result');
});
