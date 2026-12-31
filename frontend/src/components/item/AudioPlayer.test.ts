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

  it('recovers a decode error only after the signed link ages out, then bounds repeated errors', async () => {
    dom = createTestDom();
    const now = vi.spyOn(Date, 'now').mockReturnValue(1000);
    const src = 'https://example.test/audio.wav?X-Amz-Expires=120';
    const renewed = 'https://example.test/audio.wav?X-Amz-Expires=300';
    const onExpired = vi.fn(async (): Promise<AudioExpiredResult> => ({ status: 'refreshed', url: renewed }));
    const onPlaybackError = vi.fn();
    const props = { handleRef: { current: null }, onExpired, onPlaybackError };
    await dom.render(createElement(AudioPlayer, { ...props, src }));
    const audio = dom.container.querySelector('audio')!;
    const error = { code: 3 };
    Object.defineProperty(audio, 'error', { value: error });
    const fail = () => act(async () => { audio.dispatchEvent(new Event('error')); });
    now.mockReturnValue(121000);
    await fail();
    expect(onExpired).toHaveBeenCalledOnce();
    expect(onPlaybackError).not.toHaveBeenCalled();
    await dom.render(createElement(AudioPlayer, { ...props, src: renewed }));
    now.mockReturnValue(241000);
    error.code = 2;
    await fail();
    expect(onExpired).toHaveBeenCalledOnce();
    expect(onPlaybackError).toHaveBeenCalledOnce();
    now.mockReturnValue(421000);
    await fail();
    expect(onExpired).toHaveBeenCalledTimes(2);
    await fail();
    expect(onExpired).toHaveBeenCalledTimes(2);
  });

  it('does not refresh an aborted request even after expiry', async () => {
    dom = createTestDom();
    const now = vi.spyOn(Date, 'now').mockReturnValue(1000);
    const src = 'https://example.test/audio.wav?X-Amz-Expires=60';
    const onExpired = vi.fn(async (): Promise<AudioExpiredResult> => ({ status: 'refreshed', url: src }));
    await dom.render(createElement(AudioPlayer, { src, handleRef: { current: null }, onExpired }));
    const audio = dom.container.querySelector('audio')!;
    Object.defineProperty(audio, 'error', { value: { code: 1 } });
    now.mockReturnValue(61000);
    await act(async () => { audio.dispatchEvent(new Event('error')); });
    expect(onExpired).not.toHaveBeenCalled();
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
    expect(dom.container.textContent).toContain('Press Play to try again');
  });

  it('lets Play retry a failed renewal without looping on duplicate errors', async () => {
    dom = createTestDom();
    const now = vi.spyOn(Date, 'now').mockReturnValue(1000);
    const src = 'https://example.test/audio.wav?X-Amz-Expires=60';
    const onExpired = vi.fn<() => Promise<AudioExpiredResult>>()
      .mockResolvedValueOnce({ status: 'failed' })
      .mockResolvedValueOnce({ status: 'refreshed', url: src });
    await dom.render(createElement(AudioPlayer, { src, handleRef: { current: null }, onExpired }));
    const audio = dom.container.querySelector('audio')!;
    Object.defineProperty(audio, 'error', { value: { code: 3 } });
    now.mockReturnValue(61000);
    audio.currentTime = 18;
    await act(async () => { audio.dispatchEvent(new Event('error')); });
    await act(async () => { audio.dispatchEvent(new Event('error')); });
    expect(onExpired).toHaveBeenCalledOnce();
    // An error may reset the media element before the network recovers.
    audio.currentTime = 0;
    const play = dom.container.querySelector<HTMLButtonElement>('[aria-label="Play recording"]')!;
    await act(async () => { play.click(); });
    expect(onExpired).toHaveBeenCalledTimes(2);
    expect(dom.load).toHaveBeenCalledOnce();
    audio.currentTime = 0;
    await act(async () => { audio.dispatchEvent(new Event('loadedmetadata')); });
    expect(audio.currentTime).toBe(18);
    expect(dom.play).toHaveBeenCalledOnce();
    await act(async () => { audio.dispatchEvent(new Event('error')); });
    expect(onExpired).toHaveBeenCalledTimes(2);
  });

  it.each(['citation', 'scrubber'])('keeps the latest %s seek through repeated signing failures', async (source) => {
    dom = createTestDom();
    const src = 'https://example.test/audio.wav';
    const handleRef: MutableRefObject<PlayerHandle | null> = { current: null };
    const onExpired = vi.fn<() => Promise<AudioExpiredResult>>()
      .mockResolvedValueOnce({ status: 'failed' })
      .mockResolvedValueOnce({ status: 'failed' })
      .mockResolvedValueOnce({ status: 'refreshed', url: src });
    await dom.render(createElement(AudioPlayer, { src, fallbackDuration: 90, handleRef, onExpired }));
    const audio = dom.container.querySelector('audio')!;
    Object.defineProperty(audio, 'readyState', { value: 1 });
    audio.currentTime = 18;
    await act(async () => { audio.dispatchEvent(new Event('error')); });
    const play = dom.container.querySelector<HTMLButtonElement>('[aria-label="Play recording"]')!;
    const slider = dom.container.querySelector<HTMLInputElement>('input[type=range]')!;
    await act(async () => {
      if (source === 'citation') {
        handleRef.current!.seek(42);
      } else {
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(slider, '42');
        slider.dispatchEvent(new Event('input', { bubbles: true }));
      }
    });
    expect(dom.play).not.toHaveBeenCalled();
    expect(slider.value).toBe('42');
    expect(dom.container.textContent).toContain('Press Play to try again');
    await act(async () => { play.click(); });
    await act(async () => { play.click(); });
    await act(async () => { audio.dispatchEvent(new Event('loadedmetadata')); });
    expect(audio.currentTime).toBe(42);
    expect(dom.play).toHaveBeenCalledOnce();
    expect(onExpired).toHaveBeenCalledTimes(3);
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
