import type { AudioTranscription, OmittedAudioRange, TranscriptCoverage } from './api';
import { pluralize } from './format';

const SERVER_PARTIAL_PREFIX = '\u2060\u200C[Partial transcript]\u200C\u2060';
const DEFAULT_PARTIAL_WARNING =
  'Part of this recording could not be transcribed. Review the missing time ranges alongside the saved recording.';

export type PartialAwareItem = {
  id?: string;
  status?: string;
  title?: string;
  canonical_title?: string;
  original_name?: string;
  quality_warning?: string;
  omitted_ranges?: OmittedAudioRange[];
  coverage?: TranscriptCoverage;
};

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
    };
  });
}

/**
 * Derives consistent TranscriptCoverage from either the server's additive
 * `coverage` object or legacy `quality_warning` / `omitted_ranges` fields.
 */
export function getPartialCoverage(item: PartialAwareItem | null | undefined): TranscriptCoverage | null {
  if (!item) return null;
  if (item.coverage) {
    const missingRanges = normalizeRanges(item.coverage.missing_ranges);
    const warning = item.coverage.warning?.trim() || item.quality_warning?.trim() || (item.coverage.is_partial ? DEFAULT_PARTIAL_WARNING : '');
    const isPartial = Boolean(item.coverage.is_partial || warning || missingRanges.length > 0);
    return {
      status: isPartial ? 'partial' : item.coverage.status,
      is_partial: isPartial,
      warning: isPartial ? (warning || DEFAULT_PARTIAL_WARNING) : undefined,
      missing_ranges: missingRanges,
      missing_count: missingRanges.length,
      detail_path: item.coverage.detail_path || (item.id ? `/app/items/audio/${item.id}` : undefined),
    };
  }

  const missingRanges = normalizeRanges(item.omitted_ranges);
  const warning = item.quality_warning?.trim() || '';
  const isPartial = Boolean(warning || missingRanges.length > 0);
  if (!isPartial && item.status !== 'completed') {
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

export function canRetryPartialAudio(audio: AudioTranscription | null | undefined): { allowed: boolean; reason?: string } {
  if (!audio) return { allowed: false };
  if (audio.status === 'pending' || audio.status === 'processing') {
    return { allowed: false, reason: 'Transcription is already in progress.' };
  }
  if (audio.processing_stage === 'invalid_source') {
    return {
      allowed: false,
      reason: 'This recording file is invalid and cannot be repaired by retrying. Upload the original recording again if you still have it.',
    };
  }
  if (audio.audio_s3_status === 'not_configured' || (!audio.audio_s3_key && audio.audio_s3_status !== 'uploaded')) {
    return {
      allowed: false,
      reason: 'The original audio file is not stored for this recording, so it cannot be re-transcribed automatically.',
    };
  }
  return { allowed: true };
}
