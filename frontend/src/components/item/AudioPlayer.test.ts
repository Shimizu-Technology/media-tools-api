// @vitest-environment jsdom
import { act, createElement, type MutableRefObject } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AudioPlayer, type AudioExpiredResult, type PlayerHandle } from './AudioPlayer';
import { createTestDom, type TestDomHandle } from '../../lib/testDom';

let dom: TestDomHandle | null = null;

afterEach(async () => {
  if (dom) {
    await dom.cleanup();
    dom = null;
  }
});

describe('AudioPlayer recovery and lifecycle regressions', () => {
  it('reloads once when a same-second presign returns the identical URL and preserves requested seek + play', async () => {
    dom = createTestDom();
    const handleRef: MutableRefObject<PlayerHandle | null> = { current: null };
    const onExpired = vi.fn(async (): Promise<AudioExpiredResult> => ({
      status: 'refreshed',
      url: 'https://example.test/audio.m4a?sig=same',
    }));
    const onPlaybackError = vi.fn();
    const onTime = vi.fn();

    await dom.render(
      createElement(AudioPlayer, {
        src: 'https://example.test/audio.m4a?sig=same',
        fallbackDuration: 120,
        handleRef,
        onExpired,
        onTime,
        onPlaybackError,
      }),
    );

    const audio = dom.container.querySelector('audio')!;
    expect(audio).not.toBeNull();
    vi.spyOn(audio, 'readyState', 'get').mockReturnValue(0);
    vi.spyOn(audio, 'networkState', 'get').mockReturnValue(2);

    // Request a seek + play before metadata loads (e.g. clicking a missing range chip)
    await act(async () => {
      handleRef.current?.seek(42, true);
    });

    // Initial error triggers one refresh; error notice stays suppressed while refreshing
    await act(async () => {
      audio.dispatchEvent(new Event('error'));
    });

    expect(onExpired).toHaveBeenCalledTimes(1);
    expect(dom.load).toHaveBeenCalledTimes(1);
    expect(onPlaybackError).not.toHaveBeenCalled();

    // Reload succeeds: metadata arrives and flushes the preserved seek + play
    vi.spyOn(audio, 'duration', 'get').mockReturnValue(120);
    vi.spyOn(audio, 'readyState', 'get').mockReturnValue(1);
    await act(async () => {
      audio.dispatchEvent(new Event('loadedmetadata'));
    });

    expect(audio.currentTime).toBe(42);
    expect(dom.play).toHaveBeenCalledTimes(1);
    expect(onPlaybackError).not.toHaveBeenCalled();
    expect(onTime).toHaveBeenCalledWith(42, false);
    expect(dom.container.textContent).not.toContain('could not be played');
  });

  it('bounds identical-URL retries to one reload and surfaces terminal failure to parent', async () => {
    dom = createTestDom();
    const handleRef: MutableRefObject<PlayerHandle | null> = { current: null };
    const onExpired = vi.fn(async (): Promise<AudioExpiredResult> => ({
      status: 'refreshed',
      url: 'https://example.test/audio.m4a?sig=same',
    }));
    const onPlaybackError = vi.fn();

    await dom.render(
      createElement(AudioPlayer, {
        src: 'https://example.test/audio.m4a?sig=same',
        fallbackDuration: 120,
        handleRef,
        onExpired,
        onPlaybackError,
      }),
    );

    const audio = dom.container.querySelector('audio')!;

    // First error -> refreshes and calls load() once
    await act(async () => {
      audio.dispatchEvent(new Event('error'));
    });
    expect(onExpired).toHaveBeenCalledTimes(1);
    expect(dom.load).toHaveBeenCalledTimes(1);
    expect(onPlaybackError).not.toHaveBeenCalled();

    // A damaged recording can expose metadata on every reload, then fail
    // to decode. Metadata alone must never reset the retry limit.
    await act(async () => {
      audio.dispatchEvent(new Event('loadedmetadata'));
    });
    await act(async () => {
      audio.dispatchEvent(new Event('error'));
    });

    expect(onExpired).toHaveBeenCalledTimes(1);
    expect(dom.load).toHaveBeenCalledTimes(1);
    expect(onPlaybackError).toHaveBeenCalledTimes(1);
    expect(dom.container.textContent).toContain('could not be played');
  });

  it('stops on corrupt frames even after playback has started', async () => {
    dom = createTestDom();
    const src = 'https://example.test/broken.wav';
    const onExpired = vi.fn(async (): Promise<AudioExpiredResult> => ({ status: 'refreshed', url: src }));
    const onPlaybackError = vi.fn();
    await dom.render(createElement(AudioPlayer, { src, handleRef: { current: null }, onExpired, onPlaybackError }));
    const audio = dom.container.querySelector('audio')!;
    Object.defineProperty(audio, 'error', { value: { code: 3 } });
    await act(async () => {
      audio.currentTime = 30;
      audio.dispatchEvent(new Event('playing'));
      audio.dispatchEvent(new Event('error'));
    });
    expect(onExpired).not.toHaveBeenCalled();
    expect(onPlaybackError).toHaveBeenCalledOnce();
  });

  it('allows one refresh per signed-link lifetime even if playing fires between errors', async () => {
    dom = createTestDom();
    const src = 'https://example.test/audio.wav';
    const onExpired = vi.fn(async (): Promise<AudioExpiredResult> => ({ status: 'refreshed', url: src }));
    const onPlaybackError = vi.fn();
    const now = vi.spyOn(Date, 'now').mockReturnValue(1000);
    await dom.render(createElement(AudioPlayer, { src, handleRef: { current: null }, onExpired, onPlaybackError }));
    const audio = dom.container.querySelector('audio')!;
    const fail = () => act(async () => {
      audio.dispatchEvent(new Event('playing'));
      audio.dispatchEvent(new Event('error'));
    });
    await fail();
    await fail();
    expect(onExpired).toHaveBeenCalledOnce();
    expect(onPlaybackError).toHaveBeenCalledOnce();
    now.mockReturnValue(1000 + 60 * 60 * 1000);
    await fail();
    expect(onExpired).toHaveBeenCalledTimes(2);
  });

  it('marks playback failed immediately when onExpired fails instead of deadlocking', async () => {
    dom = createTestDom();
    const handleRef: MutableRefObject<PlayerHandle | null> = { current: null };
    const onExpired = vi.fn(async (): Promise<AudioExpiredResult> => ({ status: 'failed' }));
    const onPlaybackError = vi.fn();

    await dom.render(
      createElement(AudioPlayer, {
        src: 'https://example.test/audio.m4a?sig=1',
        fallbackDuration: 120,
        handleRef,
        onExpired,
        onPlaybackError,
      }),
    );

    const audio = dom.container.querySelector('audio')!;
    await act(async () => {
      audio.dispatchEvent(new Event('error'));
    });

    expect(onExpired).toHaveBeenCalledTimes(1);
    expect(onPlaybackError).toHaveBeenCalledTimes(1);
    expect(dom.container.textContent).toContain('could not be played');
  });

  it('ignores stale onExpired results after unmount so cross-route switches never leak errors', async () => {
    dom = createTestDom();
    const handleRef: MutableRefObject<PlayerHandle | null> = { current: null };
    let resolveExpired!: (value: AudioExpiredResult) => void;
    const onExpired = vi.fn(() => new Promise<AudioExpiredResult>((resolve) => {
      resolveExpired = resolve;
    }));
    const onPlaybackError = vi.fn();

    await dom.render(
      createElement(AudioPlayer, {
        src: 'https://example.test/audio-a.m4a',
        fallbackDuration: 120,
        handleRef,
        onExpired,
        onPlaybackError,
      }),
    );

    const audio = dom.container.querySelector('audio')!;
    await act(async () => {
      audio.dispatchEvent(new Event('error'));
    });
    expect(onExpired).toHaveBeenCalledTimes(1);

    // Unmount (e.g. user navigated to item B) before A's refresh resolves
    await dom.unmount();

    resolveExpired({ status: 'failed' });

    expect(onPlaybackError).not.toHaveBeenCalled();
    expect(dom.load).toHaveBeenCalledTimes(0);
  });

  it('does not reset playback errors or consume pending resume when onTime identity changes, and uses latest onTime without stale closures', async () => {
    dom = createTestDom();
    const handleRef: MutableRefObject<PlayerHandle | null> = { current: null };
    let resolveExpired!: (value: AudioExpiredResult) => void;
    const onExpired = vi.fn(() => new Promise<AudioExpiredResult>((resolve) => {
      resolveExpired = resolve;
    }));
    const onTimeV1 = vi.fn();
    const onTimeV2 = vi.fn();

    await dom.render(
      createElement(AudioPlayer, {
        src: 'https://example.test/audio.m4a?sig=1',
        fallbackDuration: 120,
        handleRef,
        onExpired,
        onTime: onTimeV1,
      }),
    );

    const audio = dom.container.querySelector('audio')!;
    // First verify active playbackError survives an onTime identity change
    vi.spyOn(audio, 'readyState', 'get').mockReturnValue(1);
    vi.spyOn(audio, 'duration', 'get').mockReturnValue(120);
    dom.play.mockRejectedValueOnce(new DOMException('blocked', 'NotAllowedError'));

    await act(async () => {
      handleRef.current?.seek(30, true);
    });
    expect(dom.container.textContent).toContain('Automatic playback was blocked');

    // Segments resolve -> parent passes a new onTime callback while src is unchanged
    await dom.render(
      createElement(AudioPlayer, {
        src: 'https://example.test/audio.m4a?sig=1',
        fallbackDuration: 120,
        handleRef,
        onExpired,
        onTime: onTimeV2,
      }),
    );
    expect(dom.container.textContent).toContain('Automatic playback was blocked');

    // Now test pending resume preservation across onTime identity change + new URL refresh
    vi.spyOn(audio, 'readyState', 'get').mockReturnValue(0);
    vi.spyOn(audio, 'networkState', 'get').mockReturnValue(2);
    await act(async () => {
      handleRef.current?.seek(55, true);
    });
    await act(async () => {
      audio.dispatchEvent(new Event('error'));
    });

    // While onExpired is in flight, onTime changes again (e.g. segments resolved)
    const onTimeV3 = vi.fn();
    await dom.render(
      createElement(AudioPlayer, {
        src: 'https://example.test/audio.m4a?sig=1',
        fallbackDuration: 120,
        handleRef,
        onExpired,
        onTime: onTimeV3,
      }),
    );

    // Now refresh resolves with a new URL and parent updates src
    resolveExpired({ status: 'refreshed', url: 'https://example.test/audio.m4a?sig=2' });
    await dom.render(
      createElement(AudioPlayer, {
        src: 'https://example.test/audio.m4a?sig=2',
        fallbackDuration: 120,
        handleRef,
        onExpired,
        onTime: onTimeV3,
      }),
    );

    // New source metadata arrives: resume target (55s, play=true) must still be intact
    // and invoke the LATEST onTimeV3 callback (not stale onTimeV1/V2).
    vi.spyOn(audio, 'duration', 'get').mockReturnValue(120);
    vi.spyOn(audio, 'readyState', 'get').mockReturnValue(1);
    await act(async () => {
      audio.dispatchEvent(new Event('loadedmetadata'));
    });

    expect(audio.currentTime).toBe(55);
    expect(dom.play).toHaveBeenCalledTimes(2); // 1 from earlier blocked play + 1 from resumed play
    expect(onTimeV3).toHaveBeenCalledWith(55, false);
    expect(onTimeV2).not.toHaveBeenCalledWith(55, expect.anything());
  });
});
