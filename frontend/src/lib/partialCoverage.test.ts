import { describe, expect, it } from 'vitest';
import type { AudioTranscription, LibraryItem, OmittedAudioRange } from './api';
import {
  canAskAboutAudio,
  canFetchAudioPlaybackUrl,
  canQuickRetryLibraryAudio,
  canonicalTitleForItem,
  evaluateAudioRetry,
  getPartialCoverage,
  hasExistingAudioResults,
  isPartialItem,
  partialBadgeLabel,
  resolveAudioPlaybackState,
  stripServerPartialDecoration,
} from './partialCoverage';
import { deepLinkAction, parseDeepLink } from './deepLink';

const SERVER_DECORATED = '\u2060\u200C[Partial transcript]\u200C\u2060 Board meeting.m4a';

const baseAudio: AudioTranscription = {
  id: 'a1',
  filename: 'rec.m4a',
  original_name: 'Rec.m4a',
  audio_s3_key: 'audio/rec.m4a',
  audio_s3_status: 'uploaded',
  duration: 120,
  language: 'en',
  transcript_text: '',
  formatted_transcript_text: '',
  formatting_status: 'none',
  word_count: 0,
  status: 'failed',
  content_type: 'general',
  key_points: [],
  action_items: [],
  decisions: [],
  summary_length: 'medium',
  summary_status: 'none',
  created_at: '2026-12-31T00:00:00Z',
};

const baseLibraryAudio: LibraryItem = {
  id: 'a1',
  item_type: 'audio',
  title: 'Rec.m4a',
  subtitle: '',
  status: 'failed',
  word_count: 0,
  duration: 120,
  page_count: 0,
  summary_status: 'none',
  favorite: false,
  archived: false,
  tags: [],
  created_at: '2026-12-31T00:00:00Z',
};

describe('partialCoverage', () => {
  it('strips only server-injected decoration and preserves user lookalikes', () => {
    expect(stripServerPartialDecoration(SERVER_DECORATED)).toBe('Board meeting.m4a');
    expect(stripServerPartialDecoration('[Partial transcript] Board meeting.m4a')).toBe('[Partial transcript] Board meeting.m4a');
    expect(stripServerPartialDecoration('[Partial transcript]')).toBe('[Partial transcript]');
    expect(
      canonicalTitleForItem({
        title: SERVER_DECORATED,
        canonical_title: 'Board meeting.m4a',
      }),
    ).toBe('Board meeting.m4a');
  });

  it('trusts structured server coverage over legacy fields while keeping compatibility fallback', () => {
    const serverComplete = getPartialCoverage({
      id: '10',
      status: 'completed',
      quality_warning: 'Stale legacy warning',
      omitted_ranges: [{ start: 0, end: 15 }],
      coverage: {
        status: 'complete',
        is_partial: false,
        missing_ranges: [],
        missing_count: 0,
      },
    });
    expect(serverComplete?.is_partial).toBe(false);
    expect(serverComplete?.status).toBe('complete');
    expect(serverComplete?.warning).toBeUndefined();
    expect(serverComplete?.missing_ranges).toEqual([]);
    expect(serverComplete?.missing_count).toBe(0);

    const serverCountOnly = getPartialCoverage({
      id: '11',
      status: 'completed',
      coverage: {
        status: 'partial',
        is_partial: true,
        warning: '2 sections were omitted.',
        missing_ranges: [],
        missing_count: 2,
      },
    });
    expect(serverCountOnly?.is_partial).toBe(true);
    expect(serverCountOnly?.missing_count).toBe(2);
    expect(partialBadgeLabel({ id: '11', coverage: serverCountOnly! })).toBe('Partial transcript · 2 missing ranges');
  });

  it('derives partial coverage from legacy warning only, ranges only, and retained partial after failure', () => {
    const warningOnly = getPartialCoverage({
      id: '1',
      status: 'completed',
      quality_warning: 'Omitted 1 section.',
      omitted_ranges: [],
    });
    expect(warningOnly?.is_partial).toBe(true);
    expect(warningOnly?.status).toBe('partial');
    expect(warningOnly?.missing_count).toBe(0);

    const rangesOnly = getPartialCoverage({
      id: '2',
      status: 'completed',
      omitted_ranges: [{ start: 10, end: 35, reason: 'silence' }],
    });
    expect(rangesOnly?.is_partial).toBe(true);
    // Older recordings have no kind, and none is made up for them.
    expect(rangesOnly?.missing_ranges[0].kind).toBeUndefined();

    const gaps: OmittedAudioRange[] = [
      { start: 0, end: 60, reason: 'no speech detected', kind: 'silence' },
      { start: 60, end: 120, reason: 'low confidence', kind: 'uncertain' },
    ];
    expect(getPartialCoverage({ id: '2', omitted_ranges: gaps })?.missing_ranges).toEqual(gaps);
    expect(getPartialCoverage({
      id: '2',
      coverage: { status: 'partial', is_partial: true, missing_ranges: gaps, missing_count: 2 },
    })?.missing_ranges).toEqual(gaps);
    expect(rangesOnly?.missing_count).toBe(1);
    expect(rangesOnly?.warning).toContain('could not be transcribed');
    expect(rangesOnly?.warning).not.toMatch(/listen/i);

    const retainedAfterFailure = getPartialCoverage({
      id: '3',
      status: 'failed',
      quality_warning: 'Earlier partial transcript retained.',
      omitted_ranges: [{ start: 60, end: 90 }],
    });
    expect(retainedAfterFailure?.is_partial).toBe(true);
    expect(retainedAfterFailure?.status).toBe('partial');

    const repaired = getPartialCoverage({
      id: '4',
      status: 'completed',
      quality_warning: '',
      omitted_ranges: [],
    });
    expect(repaired?.is_partial).toBe(false);
    expect(repaired?.status).toBe('complete');
    expect(isPartialItem({ id: '4', status: 'completed', omitted_ranges: [] })).toBe(false);
  });

  it('allows safe retry for partial and completed recordings while keeping safety guards for busy, invalid, and unavailable sources', () => {
    // Ordinary failed recording with no existing results -> safe to retry
    expect(evaluateAudioRetry(baseAudio)).toEqual({ allowed: true });
    expect(evaluateAudioRetry({ ...baseAudio, audio_s3_key: '', audio_s3_status: 'uploaded' }).allowed).toBe(false);

    // Partial completed recording with saved audio -> allowed under #150 safe replacement
    const partialCompleted = evaluateAudioRetry({
      ...baseAudio,
      status: 'completed',
      transcript_text: 'hello',
      word_count: 1,
      quality_warning: 'Omitted 0:30-0:45.',
    });
    expect(partialCompleted).toEqual({ allowed: true });

    // Partial failed recording with retained transcript -> allowed to try again
    const partialFailed = evaluateAudioRetry({
      ...baseAudio,
      status: 'failed',
      transcript_text: 'retained partial speech',
      word_count: 3,
      omitted_ranges: [{ start: 30, end: 45 }],
    });
    expect(partialFailed).toEqual({ allowed: true });
    expect(hasExistingAudioResults({ transcript_text: 'retained partial speech' })).toBe(true);

    // Playback stays enabled during a pending retry when a prior transcript is retained
    expect(canFetchAudioPlaybackUrl({ ...baseAudio, status: 'pending', transcript_text: '' })).toBe(false);
    expect(canFetchAudioPlaybackUrl({ ...baseAudio, status: 'pending', transcript_text: 'retained speech' })).toBe(true);

    // Busy summary -> blocked with plain explanation
    const busySummary = evaluateAudioRetry({ ...baseAudio, summary_status: 'processing' });
    expect(busySummary.allowed).toBe(false);
    expect(busySummary.reason).toMatch(/summary/i);

    // Invalid source -> blocked with plain explanation and no reupload prompt
    const invalidSource = evaluateAudioRetry({ ...baseAudio, processing_stage: 'invalid_source' });
    expect(invalidSource.allowed).toBe(false);
    expect(invalidSource.reason).toMatch(/valid audio/i);
    expect(invalidSource.reason).not.toMatch(/upload/i);

    // Inaccessible audio -> blocked with plain explanation
    const inaccessible = evaluateAudioRetry({
      ...baseAudio,
      audio_s3_key: undefined,
      audio_s3_status: 'not_configured',
    });
    expect(inaccessible.allowed).toBe(false);
    expect(inaccessible.reason).toMatch(/unavailable/i);
  });

  it('guards Library and Home quick retry against partial or existing-result audio rows', () => {
    expect(canQuickRetryLibraryAudio(baseLibraryAudio)).toBe(true);
    expect(canQuickRetryLibraryAudio({ ...baseLibraryAudio, audio_retry_blocked: true })).toBe(false);
    expect(canQuickRetryLibraryAudio({ ...baseLibraryAudio, quality_warning: 'Missing range' })).toBe(false);
    expect(canQuickRetryLibraryAudio({ ...baseLibraryAudio, omitted_ranges: [{ start: 5, end: 10 }] })).toBe(false);
    expect(canQuickRetryLibraryAudio({ ...baseLibraryAudio, word_count: 42 })).toBe(false);
    expect(canQuickRetryLibraryAudio({ ...baseLibraryAudio, excerpt: 'Some retained words' })).toBe(false);
    expect(canQuickRetryLibraryAudio({ ...baseLibraryAudio, summary_status: 'processing' })).toBe(false);
    expect(canQuickRetryLibraryAudio({ ...baseLibraryAudio, summary_status: 'completed' })).toBe(false);
    expect(canQuickRetryLibraryAudio({ ...baseLibraryAudio, status: 'completed' })).toBe(false);
  });

  it('distinguishes loading, unavailable, and playable-with-missing-duration states', () => {
    // Loading while URL request is in flight
    expect(
      resolveAudioPlaybackState({
        audio: { ...baseAudio, status: 'completed', duration: 0 },
        currentAudioLoaded: false,
        currentAudioUrl: '',
      }),
    ).toBe('loading');

    // Ready even when server duration metadata is 0 / missing
    expect(
      resolveAudioPlaybackState({
        audio: { ...baseAudio, status: 'completed', duration: 0 },
        currentAudioLoaded: true,
        currentAudioUrl: 'https://example.test/audio.m4a',
      }),
    ).toBe('ready');

    // Unavailable when storage is not configured
    expect(
      resolveAudioPlaybackState({
        audio: { ...baseAudio, status: 'completed', audio_s3_key: undefined, audio_s3_status: 'not_configured' },
        currentAudioLoaded: false,
        currentAudioUrl: '',
      }),
    ).toBe('unavailable');

    // Unavailable when playback URL fetch failed
    expect(
      resolveAudioPlaybackState({
        audio: { ...baseAudio, status: 'completed' },
        currentAudioLoaded: true,
        currentAudioUrl: '',
      }),
    ).toBe('unavailable');

    // Unavailable when playback itself failed
    expect(
      resolveAudioPlaybackState({
        audio: { ...baseAudio, status: 'completed' },
        currentAudioLoaded: true,
        currentAudioUrl: 'https://example.test/audio.m4a',
        playbackFailed: true,
      }),
    ).toBe('unavailable');
  });

  it('plays a queued retry that kept an earlier transcript and still waits for a first upload', () => {
    const retained = { ...baseAudio, status: 'pending' as const, transcript_text: 'Earlier verified words.', word_count: 3 };
    expect(
      resolveAudioPlaybackState({ audio: retained, currentAudioLoaded: true, currentAudioUrl: 'https://example.test/audio.m4a' }),
    ).toBe('ready');
    expect(
      resolveAudioPlaybackState({ audio: retained, currentAudioLoaded: false, currentAudioUrl: '' }),
    ).toBe('loading');
    // A first upload with no earlier words keeps the loading state, even with a URL.
    expect(
      resolveAudioPlaybackState({
        audio: { ...baseAudio, status: 'pending' },
        currentAudioLoaded: true,
        currentAudioUrl: 'https://example.test/audio.m4a',
      }),
    ).toBe('loading');
    // Audio still uploading during processing stays loading.
    expect(
      resolveAudioPlaybackState({
        audio: { ...retained, status: 'processing', audio_s3_status: 'pending' },
        currentAudioLoaded: true,
        currentAudioUrl: 'https://example.test/audio.m4a',
      }),
    ).toBe('loading');
  });

  it('reports the kept version coverage after a failed retry instead of unknown', () => {
    const kept = { ...baseAudio, status: 'failed' as const, transcript_text: 'Earlier complete words.', word_count: 3 };
    expect(getPartialCoverage(kept)?.status).toBe('complete');
    expect(getPartialCoverage({ ...kept, omitted_ranges: [{ start: 45, end: 70, reason: 'silence' }] })?.status).toBe('partial');
    expect(getPartialCoverage(baseAudio)?.status).toBe('unknown');
  });

  it('allows new questions on completed recordings and kept transcripts, not during an active retry', () => {
    const words = { transcript_text: 'Earlier verified words.' };
    expect(canAskAboutAudio({ status: 'completed', ...words })).toBe(true);
    expect(canAskAboutAudio({ status: 'failed', ...words })).toBe(true);
    expect(canAskAboutAudio({ status: 'pending', ...words })).toBe(false);
    expect(canAskAboutAudio({ status: 'processing', ...words })).toBe(false);
    expect(canAskAboutAudio({ status: 'failed', transcript_text: '   ' })).toBe(false);
    expect(canAskAboutAudio({ status: 'completed', transcript_text: '' })).toBe(false);
    expect(canAskAboutAudio(undefined)).toBe(false);
  });

  it('marks terminal pre-019 pending-storage recordings unavailable while retaining active loading states', () => {
    const pre019Completed: AudioTranscription = {
      ...baseAudio,
      status: 'completed',
      audio_s3_status: 'pending',
      audio_s3_key: '',
    };
    const pre019Failed: AudioTranscription = {
      ...baseAudio,
      status: 'failed',
      audio_s3_status: 'pending',
      audio_s3_key: undefined,
    };

    // Terminal recordings with audio_s3_status='pending' and no key are neither
    // polled nor eligible for URL fetch, so they must not stall in 'loading' or
    // leave ?t= deep links waiting forever.
    expect(canFetchAudioPlaybackUrl(pre019Completed)).toBe(false);
    expect(
      resolveAudioPlaybackState({
        audio: pre019Completed,
        currentAudioLoaded: false,
        currentAudioUrl: '',
      }),
    ).toBe('unavailable');

    const link = parseDeepLink(new URLSearchParams('t=30'), 'audio', pre019Completed.id)!;
    expect(
      deepLinkAction(link, {
        type: 'audio',
        audioPlayerReady: false,
        audioUnavailable: true,
        hasVideo: false,
        segmentsLoaded: true,
      }),
    ).toBe('skip');

    expect(canFetchAudioPlaybackUrl(pre019Failed)).toBe(false);
    expect(
      resolveAudioPlaybackState({
        audio: pre019Failed,
        currentAudioLoaded: false,
        currentAudioUrl: '',
      }),
    ).toBe('unavailable');

    // Active recordings that ARE still polling retain the 'loading' state.
    const activePending: AudioTranscription = {
      ...baseAudio,
      status: 'pending',
      audio_s3_status: 'pending',
      audio_s3_key: '',
    };
    const activeProcessingPendingStorage: AudioTranscription = {
      ...baseAudio,
      status: 'processing',
      audio_s3_status: 'pending',
      audio_s3_key: '',
    };
    const activeProcessingUploaded: AudioTranscription = {
      ...baseAudio,
      status: 'processing',
      audio_s3_status: 'uploaded',
      audio_s3_key: 'audio/in-progress.m4a',
    };

    expect(canFetchAudioPlaybackUrl(activePending)).toBe(false);
    expect(
      resolveAudioPlaybackState({
        audio: activePending,
        currentAudioLoaded: false,
        currentAudioUrl: '',
      }),
    ).toBe('loading');

    expect(canFetchAudioPlaybackUrl(activeProcessingPendingStorage)).toBe(false);
    expect(
      resolveAudioPlaybackState({
        audio: activeProcessingPendingStorage,
        currentAudioLoaded: false,
        currentAudioUrl: '',
      }),
    ).toBe('loading');

    expect(canFetchAudioPlaybackUrl(activeProcessingUploaded)).toBe(true);
    expect(
      resolveAudioPlaybackState({
        audio: activeProcessingUploaded,
        currentAudioLoaded: false,
        currentAudioUrl: '',
      }),
    ).toBe('loading');
    expect(
      resolveAudioPlaybackState({
        audio: activeProcessingUploaded,
        currentAudioLoaded: true,
        currentAudioUrl: 'https://example.test/in-progress.m4a',
      }),
    ).toBe('ready');
  });
});
