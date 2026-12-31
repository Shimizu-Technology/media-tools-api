import { formatClock } from './format';

export type PendingSeek = { seconds: number; play: boolean };

export function clampSeekTarget(seconds: number, duration?: number): number {
  const safeSeconds = Number.isFinite(seconds) && seconds > 0 ? seconds : 0;
  if (typeof duration === 'number' && Number.isFinite(duration) && duration > 0) {
    return Math.min(safeSeconds, duration);
  }
  return safeSeconds;
}

export function formatAudioPlaybackError(err: unknown, atSeconds?: number): string | null {
  const name = typeof err === 'object' && err !== null && 'name' in err ? String((err as { name?: unknown }).name) : '';
  if (name === 'AbortError') return null;
  if (name === 'NotAllowedError') {
    return typeof atSeconds === 'number' && Number.isFinite(atSeconds) && atSeconds >= 0
      ? `Automatic playback was blocked by your browser. Press play to listen from ${formatClock(atSeconds)}.`
      : 'Automatic playback was blocked by your browser. Press play to listen.';
  }
  return 'This recording could not be played right now. Try again or reload the page.';
}
