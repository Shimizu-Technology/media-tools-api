import { describe, expect, it } from 'vitest';
import type { AudioTranscription } from './api';
import {
  canRetryPartialAudio,
  canonicalTitleForItem,
  getPartialCoverage,
  isPartialItem,
  partialBadgeLabel,
  stripServerPartialDecoration,
} from './partialCoverage';

const SERVER_DECORATED = '\u2060\u200C[Partial transcript]\u200C\u2060 Board meeting.m4a';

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

  it('derives partial coverage from warning only, ranges only, and retained partial after failure', () => {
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
    expect(rangesOnly?.missing_count).toBe(1);
    expect(rangesOnly?.warning).toContain('could not be transcribed');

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

  it('formats partial badge labels clearly', () => {
    expect(partialBadgeLabel({ id: '1', quality_warning: 'Omitted speech' })).toBe('Partial transcript');
    expect(partialBadgeLabel({ id: '2', omitted_ranges: [{ start: 1, end: 5 }] })).toBe('Partial transcript · 1 missing range');
    expect(
      partialBadgeLabel({
        id: '3',
        omitted_ranges: [
          { start: 1, end: 5 },
          { start: 10, end: 20 },
        ],
      }),
    ).toBe('Partial transcript · 2 missing ranges');
  });

  it('evaluates retry eligibility honestly', () => {
    const base: AudioTranscription = {
      id: 'a1',
      filename: 'rec.m4a',
      original_name: 'Rec.m4a',
      audio_s3_key: 'audio/rec.m4a',
      audio_s3_status: 'uploaded',
      duration: 120,
      language: 'en',
      transcript_text: 'hello',
      formatted_transcript_text: '',
      formatting_status: 'none',
      word_count: 1,
      status: 'completed',
      content_type: 'general',
      key_points: [],
      action_items: [],
      decisions: [],
      summary_length: 'medium',
      summary_status: 'none',
      created_at: '2026-12-31T00:00:00Z',
    };

    expect(canRetryPartialAudio(base)).toEqual({ allowed: true });
    expect(canRetryPartialAudio({ ...base, status: 'processing' }).allowed).toBe(false);
    expect(canRetryPartialAudio({ ...base, processing_stage: 'invalid_source' }).allowed).toBe(false);
    expect(canRetryPartialAudio({ ...base, audio_s3_key: undefined, audio_s3_status: 'not_configured' }).allowed).toBe(false);
  });
});
