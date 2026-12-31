import type { LibraryItem, LibraryItemCollection } from './api';
import { formatClock } from './format';
import { dayLabel } from './libraryQuery';
import { canonicalTitleForItem } from './partialCoverage';
import { normalizeWaveform } from './waveform';

export type ItemDetailType = 'transcript' | 'audio' | 'pdf';

export function normalizeItemType(itemType: LibraryItem['item_type'] | ItemDetailType): ItemDetailType {
  return itemType === 'youtube' ? 'transcript' : itemType;
}

export function itemDetailPath(itemType: LibraryItem['item_type'] | ItemDetailType, itemId: string): string {
  return `/app/items/${normalizeItemType(itemType)}/${itemId}`;
}

export function itemTypeLabel(itemType: LibraryItem['item_type'] | ItemDetailType): 'Video' | 'Recording' | 'PDF' {
  switch (normalizeItemType(itemType)) {
    case 'transcript': return 'Video';
    case 'audio': return 'Recording';
    case 'pdf': return 'PDF';
  }
}

/**
 * Status only shows when something needs attention or is still moving. A
 * finished item shows nothing at all.
 */
export function itemAttention(item: Pick<LibraryItem, 'item_type' | 'status' | 'summary_status' | 'word_count'> & Partial<Pick<LibraryItem, 'coverage'>>): { kind: 'processing' | 'failed'; label: string } | null {
  if (item.status === 'failed') {
    // A failed or rejected retry keeps the earlier words, matching the detail page (#150).
    // Collection rows carry no word count, so the server's coverage for the
    // kept version ("complete" or "partial") counts too; a failure with no
    // words reports "unknown".
    const keptCoverage = item.coverage?.status === 'complete' || item.coverage?.status === 'partial';
    if (item.item_type === 'audio' && (item.word_count > 0 || keptCoverage)) return { kind: 'failed', label: 'Earlier transcript kept' };
    return { kind: 'failed', label: item.item_type === 'audio' ? 'Transcription failed' : item.item_type === 'pdf' ? 'Could not read this PDF' : 'Could not get the transcript' };
  }
  if (item.status !== 'pending' && item.status !== 'processing') return null;
  const summarizing = item.summary_status === 'pending' || item.summary_status === 'processing';
  if (summarizing && item.word_count > 0) return { kind: 'processing', label: 'Writing summary' };
  if (item.item_type === 'pdf') return { kind: 'processing', label: 'Reading PDF' };
  if (item.item_type === 'youtube') return { kind: 'processing', label: 'Getting transcript' };
  return { kind: 'processing', label: item.status === 'pending' ? 'Waiting to transcribe' : 'Transcribing' };
}

const MEDIA_EXTENSION = /\.(m4a|mp3|wav|caf|aac|ogg|flac|webm|mp4|mov|qta)$/i;

/** A title as people read it: "Planning call", not "Planning call.m4a". Display only. */
export function displayTitle(title: string): string {
  const trimmed = title.trim();
  return trimmed.replace(MEDIA_EXTENSION, '') || trimmed;
}

/** Clean display title for a LibraryItem, preferring canonical_title over decorated compatibility labels. */
export function canonicalLibraryTitle(item: Pick<LibraryItem, 'title' | 'canonical_title'>): string {
  return displayTitle(canonicalTitleForItem(item)) || displayTitle(item.title);
}

export type ItemRowView = {
  excerpt: string | null;
  waveform: number[] | null;
  collection: LibraryItemCollection | null;
  /** 8:36 for media, 18p for a PDF. */
  length: string;
  /** Where it came from, when that is not obvious: a channel, or PDF. */
  source: string;
  day: string;
};

/**
 * One item as a row reads it. `excerpt`, `waveform` and `collections` are absent
 * on servers that predate them and empty until a backfill reaches the item, so
 * each collapses to null and the row drops that line or shows the type icon.
 */
export function itemRowView(item: LibraryItem, now = new Date()): ItemRowView {
  const created = new Date(item.created_at);
  const channel = item.subtitle && item.subtitle !== 'Unknown channel' ? item.subtitle : '';
  return {
    excerpt: item.excerpt?.trim() || null,
    waveform: item.item_type === 'audio' ? normalizeWaveform(item.waveform) : null,
    collection: item.collections?.[0] ?? null,
    length: item.item_type === 'pdf' ? (item.page_count ? `${item.page_count}p` : '') : item.duration >= 1 ? formatClock(item.duration) : '',
    source: item.item_type === 'pdf' ? 'PDF' : item.item_type === 'youtube' ? channel || 'Video' : '',
    day: Number.isNaN(created.getTime()) ? '' : dayLabel(created, now),
  };
}
