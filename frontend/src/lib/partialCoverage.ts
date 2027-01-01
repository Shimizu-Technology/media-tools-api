import type { AudioTranscription, LibraryItem, OmittedAudioRange, TranscriptCoverage } from './api';
import { pluralize } from './format';

const SERVER_PARTIAL_PREFIX = '\u2060\u200C[Partial transcript]\u200C\u2060';
const DEFAULT_PARTIAL_WARNING =
  'Part of this recording could not be transcribed. Review the transcript carefully before relying on it.';

export type PartialAwareItem = {
  id?: string;
  status?: string;
  title?: string;
  canonical_title?: string;
  original_name?: string;
  quality_warning?: string;
  omitted_ranges?: OmittedAudioRange[];
  coverage?: TranscriptCoverage;
  transcript_text?: string;
};

export type AudioPlaybackState = 'loading' | 'ready' | 'unavailable';

/**
 * Strips at most one server-injected compatibility prefix. Plain user-typed
 * titles—even if literally "[Partial transcript] ..."—are preserved untouched.
 */
export function stripServerPartialDecoration(title: string): string {
  const trimmed = title.trim();
  if (!trimmed.startsWith(SERVER_PARTIAL_PREFIX)) return trimmed;
  return trimmed.slice(SERVER_PARTIAL_PREFIX.length).trim();
}

/**
 * Returns the clean canonical title for display in updated web surfaces.
 */
export function canonicalTitleForItem(item: PartialAwareItem): string {
  if (item.canonical_title?.trim()) return item.canonical_title.trim();
  if (item.original_name?.trim()) return item.original_name.trim();
  if (item.title) return stripServerPartialDecoration(item.title);
  return '';
}

function normalizeRanges(ranges?: OmittedAudioRange[]): OmittedAudioRange[] {
  if (!Array.isArray(ranges) || ranges.length === 0) return [];
  return ranges.map((range) => {
    const start = Number.isFinite(range.start) && range.start >= 0 ? range.start : 0;
    const end = Number.isFinite(range.end) && range.end >= start ? range.end : start;
    return {
      start,
      end,
      reason: range.reason?.trim() || undefined,
      kind: range.kind,
    };
  });
}

/**
 * Derives consistent TranscriptCoverage from the server's structured `coverage`
 * object when present, or falls back to legacy `quality_warning` / `omitted_ranges`
 * fields on older server responses.
 */
export function getPartialCoverage(item: PartialAwareItem | null | undefined): TranscriptCoverage | null {
  if (!item) return null;
  if (item.coverage) {
    const isPartial = Boolean(item.coverage.is_partial);
    const missingRanges = isPartial ? normalizeRanges(item.coverage.missing_ranges) : [];
    const rawCount = item.coverage.missing_count;
    const missingCount = isPartial
      ? (typeof rawCount === 'number' && Number.isFinite(rawCount) && rawCount >= 0
        ? Math.max(Math.floor(rawCount), missingRanges.length)
        : missingRanges.length)
      : 0;
    const warning = isPartial ? (item.coverage.warning?.trim() || DEFAULT_PARTIAL_WARNING) : undefined;
    const status = item.coverage.status || (isPartial ? 'partial' : 'unknown');
    return {
      status,
      is_partial: isPartial,
      warning,
      missing_ranges: missingRanges,
      missing_count: missingCount,
      detail_path: item.coverage.detail_path || (item.id ? `/app/items/audio/${item.id}` : undefined),
    };
  }

  const missingRanges = normalizeRanges(item.omitted_ranges);
  const warning = item.quality_warning?.trim() || '';
  const isPartial = Boolean(warning || missingRanges.length > 0);
  // A failed retry that kept earlier words reports that version's coverage (#150).
  const keptEarlierWords = item.status === 'failed' && Boolean(item.transcript_text?.trim());
  if (!isPartial && item.status !== 'completed' && !keptEarlierWords) {
    return {
      status: 'unknown',
      is_partial: false,
      missing_ranges: [],
      missing_count: 0,
      detail_path: item.id ? `/app/items/audio/${item.id}` : undefined,
    };
  }
  return {
    status: isPartial ? 'partial' : 'complete',
    is_partial: isPartial,
    warning: isPartial ? (warning || DEFAULT_PARTIAL_WARNING) : undefined,
    missing_ranges: missingRanges,
    missing_count: missingRanges.length,
    detail_path: item.id ? `/app/items/audio/${item.id}` : undefined,
  };
}

export function isPartialItem(item: PartialAwareItem | null | undefined): boolean {
  return Boolean(getPartialCoverage(item)?.is_partial);
}

export function partialBadgeLabel(item: PartialAwareItem | null | undefined): string {
  const coverage = getPartialCoverage(item);
  if (!coverage?.is_partial) return '';
  if (coverage.missing_count > 0) {
    return `Partial transcript · ${pluralize(coverage.missing_count, 'missing range')}`;
  }
  return 'Partial transcript';
}

type ExistingResultCandidate = Partial<Pick<
  AudioTranscription,
  'transcript_text' | 'formatted_transcript_text' | 'word_count' | 'summary_text' | 'key_points' | 'action_items' | 'decisions'
>> & { summary_status?: string; excerpt?: string };

/**
 * Mirrors the API rule for new questions about a recording: a completed
 * recording, or one whose latest retry failed, stopped or was rejected while
 * its earlier transcript was kept (#150). An active retry stays read-only.
 */
export function canAskAboutAudio(audio: Pick<AudioTranscription, 'status' | 'transcript_text'> | null | undefined): boolean {
  if (!audio?.transcript_text?.trim()) return false;
  return audio.status === 'completed' || audio.status === 'failed';
}

/**
 * True when an audio item already has saved transcript or summary content that
 * a destructive one-tap retry would overwrite before safe replacement ships.
 */
export function hasExistingAudioResults(item: ExistingResultCandidate | null | undefined): boolean {
  if (!item) return false;
  if (item.transcript_text?.trim()) return true;
  if (item.formatted_transcript_text?.trim()) return true;
  if (typeof item.word_count === 'number' && item.word_count > 0) return true;
  if (item.excerpt?.trim()) return true;
  if (item.summary_text?.trim()) return true;
  if (item.summary_status === 'completed') return true;
  if (item.key_points?.length || item.action_items?.length || item.decisions?.length) return true;
  return false;
}

/**
 * One-tap retry on Library and Home rows is only safe for ordinary failed audio
 * items with no existing transcript or summary results and no active summary job.
 */
export function canQuickRetryLibraryAudio(item: LibraryItem | null | undefined): boolean {
  if (!item || item.item_type !== 'audio' || item.status !== 'failed') return false;
  if (item.audio_retry_blocked || isPartialItem(item) || hasExistingAudioResults(item)) return false;
  if (item.summary_status === 'pending' || item.summary_status === 'processing') return false;
  return true;
}

/**
 * Evaluates whether an audio recording can safely be retried.
 * Safe replacement (#150) preserves the earlier transcript, evidence, summary
 * and conversation until a replacement with equal or better coverage is
 * verified, so partial and completed recordings with saved audio can be
 * retried directly.
 */
export function evaluateAudioRetry(audio: AudioTranscription | null | undefined): { allowed: boolean; reason?: string } {
  if (!audio) return { allowed: false };
  if (audio.status === 'pending' || audio.status === 'processing') {
    return { allowed: false, reason: 'Transcription is already in progress.' };
  }
  if (audio.summary_status === 'pending' || audio.summary_status === 'processing') {
    return {
      allowed: false,
      reason: 'A summary is currently being written for this recording. Wait for it to finish before trying again.',
    };
  }
  if (audio.processing_stage === 'invalid_source') {
    return {
      allowed: false,
      reason: 'This recording file could not be read as valid audio, so retrying it automatically will not succeed.',
    };
  }
  if (audio.audio_s3_status === 'not_configured' || audio.audio_s3_status === 'failed' || !audio.audio_s3_key) {
    return {
      allowed: false,
      reason: 'The saved audio file is unavailable for this recording, so it cannot be retried automatically.',
    };
  }
  return { allowed: true };
}

/**
 * True when the audio item is eligible to request a signed playback URL.
 * Shared between ItemDetailPage's fetch effect and resolveAudioPlaybackState
 * so UI loading states and deep links never wait on a URL that will not be fetched.
 */
export function canFetchAudioPlaybackUrl(audio: AudioTranscription | null | undefined): boolean {
  if (!audio) return false;
  if (audio.status === 'pending' && !hasExistingAudioResults(audio)) return false;
  if (audio.audio_s3_status === 'pending' || audio.audio_s3_status === 'not_configured' || audio.audio_s3_status === 'failed') {
    return false;
  }
  return Boolean(audio.audio_s3_key || audio.audio_s3_status === 'uploaded');
}

/**
 * Resolves playback availability without conflating loading with unavailable
 * or treating missing server duration metadata as unplayable.
 * Only reports `loading` when polling is active for an in-flight recording
 * or when a playback URL fetch is actually eligible and still pending.
 */
export function resolveAudioPlaybackState({
  audio,
  currentAudioLoaded,
  currentAudioUrl,
  playbackFailed = false,
}: {
  audio: AudioTranscription | null | undefined;
  currentAudioLoaded: boolean;
  currentAudioUrl: string;
  playbackFailed?: boolean;
}): AudioPlaybackState {
  if (!audio) return 'unavailable';
  if (audio.audio_s3_status === 'not_configured' || audio.audio_s3_status === 'failed') {
    return 'unavailable';
  }
  const activeRecording = audio.status === 'pending' || audio.status === 'processing';
  // A queued retry that kept an earlier transcript plays like any saved
  // recording. A first upload still waits for its audio.
  const firstPending = audio.status === 'pending' && !hasExistingAudioResults(audio);
  if (firstPending || (activeRecording && audio.audio_s3_status === 'pending')) {
    return 'loading';
  }
  if (!canFetchAudioPlaybackUrl(audio) && !currentAudioUrl) {
    return 'unavailable';
  }
  if (playbackFailed) return 'unavailable';
  if (!currentAudioLoaded) return 'loading';
  return currentAudioUrl ? 'ready' : 'unavailable';
}
