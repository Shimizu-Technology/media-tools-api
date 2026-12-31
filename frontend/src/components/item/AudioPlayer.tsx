import { useCallback, useEffect, useMemo, useRef, useState, type MutableRefObject, type PointerEvent as ReactPointerEvent } from 'react';
import { Pause, Play } from 'lucide-react';
import { clampSeekTarget, formatAudioPlaybackError, type PendingSeek } from '../../lib/audioSeek';
import { formatClock } from '../../lib/format';
import { normalizeWaveform } from '../../lib/waveform';
import { Notice } from '../ui/Field';
import { Waveform } from '../ui/Waveform';

export type PlayerHandle = { seek: (seconds: number, play?: boolean) => void };

export type AudioExpiredResult =
  | { status: 'refreshed'; url: string }
  | { status: 'failed' }
  | { status: 'aborted' };

const SPEEDS = [1, 1.25, 1.5, 2, 0.75];
const BAR_SPACING_PX = 5;
const TOUCH_SLOP_PX = 6;

/**
 * The waveform player: tap or drag the waveform to seek, or use the arrow keys
 * on its slider. A recording with no waveform yet gets a plain scrubber instead.
 * The element keeps its position when the page refreshes the item in the
 * background, because the source only changes when the item does.
 */
export function AudioPlayer({ src, fallbackDuration, waveform, handleRef, onExpired, onTime, onPlaybackError }: {
  src: string;
  fallbackDuration?: number;
  waveform?: number[];
  handleRef: MutableRefObject<PlayerHandle | null>;
  /** The signed URL expired; the parent fetches a new one. */
  onExpired: () => Promise<AudioExpiredResult> | AudioExpiredResult | void;
  onTime?: (seconds: number, playing: boolean) => void;
  onPlaybackError?: () => void;
}) {
  const audioRef = useRef<HTMLAudioElement>(null);
  const resumeTargetRef = useRef<PendingSeek | null>(null);
  const pendingSeekRef = useRef<PendingSeek | null>(null);
  const retriedExpiredRef = useRef(false);
  const refreshInFlightRef = useRef(false);
  const refreshTokenRef = useRef(0);
  const mountedRef = useRef(true);
  const srcRef = useRef(src);
  const prevSrcRef = useRef(src);
  const onTimeRef = useRef(onTime);
  const onExpiredRef = useRef(onExpired);
  const onPlaybackErrorRef = useRef(onPlaybackError);
  const surfaceRef = useRef<HTMLDivElement>(null);
  const dragRef = useRef<{ startX: number; touch: boolean; moved: boolean } | null>(null);
  const [playing, setPlaying] = useState(false);
  const [time, setTime] = useState(0);
  const [duration, setDuration] = useState(fallbackDuration || 0);
  const [speed, setSpeed] = useState(1);
  const [playbackError, setPlaybackError] = useState('');
  const [width, setWidth] = useState(0);
  const peaks = useMemo(() => normalizeWaveform(waveform), [waveform]);

  useEffect(() => {
    onTimeRef.current = onTime;
    onExpiredRef.current = onExpired;
    onPlaybackErrorRef.current = onPlaybackError;
  }, [onTime, onExpired, onPlaybackError]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      refreshTokenRef.current += 1;
      refreshInFlightRef.current = false;
    };
  }, []);

  const applyImmediateSeek = useCallback((audio: HTMLAudioElement, seconds: number, play: boolean) => {
    const clamped = clampSeekTarget(seconds, audio.duration);
    try {
      audio.currentTime = clamped;
    } catch {
      pendingSeekRef.current = { seconds: clamped, play };
      setTime(clamped);
      return;
    }
    pendingSeekRef.current = null;
    setTime(clamped);
    onTimeRef.current?.(clamped, !audio.paused);
    if (play) {
      void audio.play().catch((err: unknown) => {
        const msg = formatAudioPlaybackError(err, clamped);
        if (msg) setPlaybackError(msg);
      });
    }
  }, []);

  const flushPendingSeek = useCallback((audio: HTMLAudioElement) => {
    const pending = pendingSeekRef.current;
    if (!pending) return;
    applyImmediateSeek(audio, pending.seconds, pending.play);
  }, [applyImmediateSeek]);

  const failPlayback = useCallback(() => {
    refreshInFlightRef.current = false;
    resumeTargetRef.current = null;
    pendingSeekRef.current = null;
    setPlaying(false);
    setPlaybackError('This recording could not be played. Try reloading the page.');
    onPlaybackErrorRef.current?.();
  }, []);

  const handleAudioError = useCallback(() => {
    if (refreshInFlightRef.current) return;
    // Most often an expired link. Ask for a fresh one once.
    if (!retriedExpiredRef.current) {
      retriedExpiredRef.current = true;
      refreshInFlightRef.current = true;
      const audio = audioRef.current;
      resumeTargetRef.current = pendingSeekRef.current
        ? { ...pendingSeekRef.current }
        : { seconds: audio?.currentTime ?? 0, play: Boolean(audio && !audio.paused) };
      const token = ++refreshTokenRef.current;
      const errorSrc = srcRef.current;
      void Promise.resolve(onExpiredRef.current())
        .then((result) => {
          if (!mountedRef.current || refreshTokenRef.current !== token) return;
          refreshInFlightRef.current = false;
          if (!result || result.status === 'aborted') return;
          if (result.status === 'failed' || !result.url) {
            failPlayback();
            return;
          }
          // Same-second presigns can return an identical URL, so React will not
          // update `src`. Reload explicitly once (bounded by retriedExpiredRef).
          if (result.url === errorSrc) {
            const target = resumeTargetRef.current;
            resumeTargetRef.current = null;
            if (target && !pendingSeekRef.current) {
              pendingSeekRef.current = target;
            }
            const currentAudio = audioRef.current;
            if (currentAudio) {
              currentAudio.load();
            } else {
              failPlayback();
            }
          }
        })
        .catch(() => {
          if (!mountedRef.current || refreshTokenRef.current !== token) return;
          failPlayback();
        });
      return;
    }
    failPlayback();
  }, [failPlayback]);

  useEffect(() => {
    handleRef.current = {
      seek: (seconds, play = true) => {
        const audio = audioRef.current;
        if (!audio) return;
        const target = clampSeekTarget(seconds);
        setPlaybackError('');
        if (audio.readyState >= 1) {
          applyImmediateSeek(audio, target, play);
          return;
        }
        // Before metadata loads, browsers ignore or clamp currentTime=target to 0.
        // Queue the seek so loadedmetadata/canplay lands on the exact range start.
        pendingSeekRef.current = { seconds: target, play };
        setTime(target);
        if (audio.networkState === 0 && !refreshInFlightRef.current) audio.load();
      },
    };
    return () => { handleRef.current = null; };
  }, [applyImmediateSeek, handleRef]);

  // A new signed URL for the same recording: carry on from the same moment.
  // Decoupled from callback identities so segments resolving never clears
  // playback errors or prematurely consumes a pending resume target.
  useEffect(() => {
    if (prevSrcRef.current === src) return;
    prevSrcRef.current = src;
    srcRef.current = src;
    refreshInFlightRef.current = false;
    queueMicrotask(() => setPlaybackError(''));
    if (!resumeTargetRef.current) return;
    const target = resumeTargetRef.current;
    resumeTargetRef.current = null;
    if (!pendingSeekRef.current) {
      pendingSeekRef.current = target;
    }
  }, [src]);

  // As many bars as fit, so a phone and a wide window both read cleanly.
  useEffect(() => {
    const surface = surfaceRef.current;
    if (!surface || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(([entry]) => setWidth(entry.contentRect.width));
    observer.observe(surface);
    return () => observer.disconnect();
  }, [peaks]);

  const toggle = () => {
    const audio = audioRef.current;
    if (!audio) return;
    setPlaybackError('');
    if (audio.paused) {
      void audio.play().catch((err: unknown) => {
        const msg = formatAudioPlaybackError(err);
        if (msg) setPlaybackError(msg);
      });
    } else {
      audio.pause();
    }
  };

  const cycleSpeed = () => {
    const next = SPEEDS[(SPEEDS.indexOf(speed) + 1) % SPEEDS.length];
    setSpeed(next);
    if (audioRef.current) audioRef.current.playbackRate = next;
  };

  const total = duration || fallbackDuration || 0;
  const position = Math.min(time, total || 1);

  const seekTo = (seconds: number) => {
    const audio = audioRef.current;
    if (!audio) return;
    setPlaybackError('');
    if (audio.readyState >= 1) {
      applyImmediateSeek(audio, seconds, false);
    } else {
      const target = clampSeekTarget(seconds);
      pendingSeekRef.current = { seconds: target, play: false };
      setTime(target);
    }
  };

  const seekToPointer = (clientX: number) => {
    const rect = surfaceRef.current?.getBoundingClientRect();
    if (!rect || rect.width === 0 || !total) return;
    seekTo(Math.min(1, Math.max(0, (clientX - rect.left) / rect.width)) * total);
  };

  // A mouse seeks on press. A finger might be scrolling the page, so it seeks on
  // a tap or once it moves sideways; a vertical scroll cancels the pointer.
  const onPointerDown = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (event.button !== 0) return;
    const touch = event.pointerType !== 'mouse';
    dragRef.current = { startX: event.clientX, touch, moved: false };
    event.currentTarget.setPointerCapture(event.pointerId);
    if (!touch) seekToPointer(event.clientX);
  };
  const onPointerMove = (event: ReactPointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current;
    if (!drag) return;
    if (drag.touch && !drag.moved && Math.abs(event.clientX - drag.startX) < TOUCH_SLOP_PX) return;
    drag.moved = true;
    seekToPointer(event.clientX);
  };
  const onPointerUp = (event: ReactPointerEvent<HTMLDivElement>) => {
    const drag = dragRef.current;
    dragRef.current = null;
    if (drag?.touch && !drag.moved) seekToPointer(event.clientX);
  };

  const slider = (className: string) => (
    <input
      type="range"
      min={0}
      max={total || 1}
      step={peaks ? 5 : 0.1}
      value={position}
      onChange={(event) => seekTo(Number(event.target.value))}
      aria-label="Position"
      aria-valuetext={`${formatClock(time)} of ${formatClock(total)}`}
      className={className}
      style={{ ['--progress' as string]: `${total ? (position / total) * 100 : 0}%` }}
    />
  );

  return (
    <div className="mt-3 rounded-lg bg-surface p-3.5">
      <audio
        ref={audioRef}
        src={src}
        preload="metadata"
        onPlay={(event) => { setPlaying(true); setPlaybackError(''); onTime?.(event.currentTarget.currentTime, true); }}
        onPause={(event) => { setPlaying(false); onTime?.(event.currentTarget.currentTime, false); }}
        onEnded={() => setPlaying(false)}
        onTimeUpdate={(event) => { setTime(event.currentTarget.currentTime); onTime?.(event.currentTarget.currentTime, !event.currentTarget.paused); }}
        onLoadedMetadata={(event) => {
          if (Number.isFinite(event.currentTarget.duration)) setDuration(event.currentTarget.duration);
          event.currentTarget.playbackRate = speed;
          retriedExpiredRef.current = false;
          refreshInFlightRef.current = false;
          setPlaybackError('');
          flushPendingSeek(event.currentTarget);
        }}
        onCanPlay={(event) => {
          flushPendingSeek(event.currentTarget);
        }}
        onError={handleAudioError}
      />
      {peaks ? (
        <div
          ref={surfaceRef}
          onPointerDown={onPointerDown}
          onPointerMove={onPointerMove}
          onPointerUp={onPointerUp}
          onPointerCancel={() => { dragRef.current = null; }}
          className="relative h-[4.25rem] cursor-pointer touch-pan-y select-none rounded-sm has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-4 has-[:focus-visible]:outline-accent-text"
        >
          <Waveform peaks={peaks} bars={Math.max(16, Math.floor((width || 320) / BAR_SPACING_PX))} progress={total ? position / total : 0} className="h-full w-full" />
          {slider('sr-only')}
        </div>
      ) : slider('scrubber h-11 w-full')}
      <div className="mt-2 grid grid-cols-[1fr_auto_1fr] items-center">
        <span className="font-mono text-meta">{formatClock(time)}</span>
        <button type="button" onClick={toggle} aria-label={playing ? 'Pause' : 'Play recording'} className="pressable flex h-12 w-12 items-center justify-center rounded-full bg-accent-fill text-on-accent">
          {playing ? <Pause className="h-5 w-5 fill-current" /> : <Play className="ml-0.5 h-5 w-5 fill-current" />}
        </button>
        <span className="flex items-center justify-end gap-1">
          <button type="button" onClick={cycleSpeed} aria-label={`Playback speed ${speed}×`} className="pressable inline-flex h-11 min-w-11 items-center justify-center rounded-full px-1 font-mono text-meta font-semibold text-accent-text hover:bg-fill">{speed}×</button>
          <span className="font-mono text-meta text-text-secondary">{formatClock(total)}</span>
        </span>
      </div>
      {playbackError && <div className="mt-3"><Notice tone="error">{playbackError}</Notice></div>}
    </div>
  );
}
