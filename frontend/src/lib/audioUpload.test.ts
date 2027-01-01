// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MAX_API_FALLBACK_BYTES, uploadAudio, uploadFailureMessage } from './mediaUpload';
import { discardRecording, uploadRecording } from './recordingUpload';
import { deleteRecordingDraft, isRecordingDraftGone, type PendingRecording } from './recordingStore';
import { installUploadServer } from './testUploadServer';

vi.mock('./recordingStore', () => ({
  deleteRecordingDraft: vi.fn().mockResolvedValue(undefined),
  isRecordingDraftGone: vi.fn().mockResolvedValue(false),
}));

const newFile = () => new File(['audio'], 'lecture.m4a', { type: 'audio/mp4' });
const storageError = { status: 502, body: { error: 'storage_error', message: 'Uploaded object could not be verified', code: 502 } };
const notStored = { status: 404, body: { error: 'upload_not_found', message: 'The uploaded file is not in storage. Send it again.', code: 404 } };
const serverDown = { status: 503, body: { error: 'database_unavailable', message: 'Please try again shortly', code: 503 } };
const recording: PendingRecording = { id: 'draft-1', blob: new Blob(['audio'], { type: 'audio/webm' }), mimeType: 'audio/webm', durationSeconds: 5, createdAt: 1_790_000_000_000 };

describe('sending audio', () => {
  let server: ReturnType<typeof installUploadServer>;

  beforeEach(() => {
    vi.useFakeTimers();
    localStorage.clear();
    vi.mocked(deleteRecordingDraft).mockClear();
    server = installUploadServer();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  /** Runs an upload to its end, letting every retry delay pass. */
  async function settle<T>(upload: Promise<T>): Promise<{ value?: T; message?: string }> {
    const result = upload.then((value) => ({ value }), (error: unknown) => ({ message: uploadFailureMessage(error) }));
    await vi.runAllTimersAsync();
    return result;
  }

  it('does not send the file through the API when storage, the network or the server fails', async () => {
    server.queues.storage.push('reply-lost');
    expect((await settle(uploadAudio(newFile()))).message).toBe('The upload did not finish: The connection was lost. Check your internet connection.');
    server.queues.storage.push(403);
    expect((await settle(uploadAudio(newFile()))).message).toContain('Storage did not accept the file (error 403)');
    server.queues.presign.push(serverDown);
    expect((await settle(uploadAudio(newFile()))).message).toContain('Please try again shortly');
    server.queues.presign.push('network-error');
    expect((await settle(uploadAudio(newFile()))).message).toContain('Check your internet connection');
    expect(server.callsTo('/audio/transcribe')).toHaveLength(0);
  });

  it.each([
    ['has no upload endpoint', { status: 404, body: { error: 'not_found', message: 'Not found', code: 404 } }],
    ['has no storage configured', { status: 503, body: { error: 'storage_unavailable', message: 'Audio storage is not configured.', code: 503 } }],
  ])('sends the file through the API only when the server %s', async (_case, reply) => {
    server.queues.presign.push(reply);
    expect((await settle(uploadAudio(newFile()))).value).toMatchObject({ id: 'item-from-api' });
    expect(server.callsTo('storage.test')).toHaveLength(0);
  });

  it('asks again with the same object key when the confirmation is lost', async () => {
    server.queues.complete.push('network-error', 'cut-off', serverDown);
    expect((await settle(uploadAudio(newFile()))).value).toMatchObject({ id: 'item-1' });
    expect(server.callsTo('complete').map((call) => call.body)).toEqual(Array(4).fill({ object_key: 'audio/1.webm', original_name: 'lecture.m4a', size_bytes: 5 }));
    expect(server.callsTo('storage.test')).toHaveLength(1);
  });

  it('gives up after a few spaced attempts, and trying again only confirms', async () => {
    const file = newFile();
    server.queues.complete.push(...Array(5).fill('network-error'));
    const started = Date.now();
    expect((await settle(uploadAudio(file))).message).toContain('It will not be sent twice');
    expect(server.callsTo('complete')).toHaveLength(5);
    expect(Date.now() - started).toBeGreaterThanOrEqual(30_000);

    expect((await settle(uploadAudio(file))).value).toMatchObject({ id: 'item-1' });
    expect(server.callsTo('presign')).toHaveLength(1);
    expect(server.callsTo('storage.test')).toHaveLength(1);
  });

  it('does not repeat an answer the server means', async () => {
    server.queues.complete.push({ status: 402, body: { error: 'monthly_transcription_cap', message: 'Monthly transcription limit reached; try again next month', code: 402 } });
    expect((await settle(uploadAudio(newFile()))).message).toContain('Monthly transcription limit reached');
    expect(server.callsTo('complete')).toHaveLength(1);
  });

  it('sends the file again when the server no longer accepts the stored one', async () => {
    const file = newFile();
    server.queues.complete.push(...Array(5).fill(serverDown), { status: 403, body: { error: 'forbidden', message: 'Upload session not found', code: 403 } });
    await settle(uploadAudio(file));
    expect((await settle(uploadAudio(file))).value).toMatchObject({ id: 'item-1' });
    expect(server.callsTo('complete').at(-1)?.body).toMatchObject({ object_key: 'audio/2.webm' });
  });

  it('keeps asking about the stored file while storage cannot be checked, and sends it again only when it is not there', async () => {
    const file = newFile();
    server.queues.complete.push(...Array(10).fill(storageError), notStored);
    await settle(uploadAudio(file));
    expect((await settle(uploadAudio(file))).message).toContain('It will not be sent twice');
    expect(server.callsTo('storage.test')).toHaveLength(1);
    expect(new Set(server.callsTo('complete').map((call) => JSON.stringify(call.body))).size).toBe(1);

    expect((await settle(uploadAudio(file))).value).toMatchObject({ id: 'item-1' });
    expect(server.callsTo('storage.test')).toHaveLength(2);
  });

  describe('on a network that blocks storage', () => {
    it('sends a small file through the API', async () => {
      server.queues.storage.push('network-error');
      expect((await settle(uploadAudio(newFile()))).value).toMatchObject({ id: 'item-from-api' });
      expect(server.callsTo('/audio/transcribe')).toHaveLength(1);
      expect(server.callsTo('complete')).toHaveLength(0);
    });

    it('does not send a larger file through the API', async () => {
      const file = Object.defineProperty(newFile(), 'size', { value: MAX_API_FALLBACK_BYTES + 1 });
      server.queues.storage.push('network-error');
      expect((await settle(uploadAudio(file))).message).toContain('The connection was lost');
      expect(server.callsTo('/audio/transcribe')).toHaveLength(0);
    });

    it('never uses the API after asking the server about a stored file', async () => {
      const file = newFile();
      server.queues.complete.push(...Array(5).fill('network-error'), notStored);
      await settle(uploadAudio(file));
      server.queues.storage.push('network-error');
      expect((await settle(uploadAudio(file))).message).toContain('The connection was lost');
      expect(server.callsTo('/audio/transcribe')).toHaveLength(0);
    });

    it.each([
      ['a file', () => { const file = newFile(); return () => uploadAudio(file); }],
      ['a recording', () => () => uploadRecording(recording)],
    ])('does not repeat the API attempt for %s when its answer was lost', async (_case, prepare) => {
      const send = prepare();
      server.queues.storage.push('network-error', 'network-error');
      server.queues.transcribe.push('network-error');
      expect((await settle(send())).message).toContain('Check your library before you try again');
      expect((await settle(send())).message).toContain('The connection was lost');
      expect(server.callsTo('/audio/transcribe')).toHaveLength(1);
    });

    it('may use the API again after a clear refusal', async () => {
      const file = newFile();
      server.queues.storage.push('network-error', 'network-error');
      server.queues.transcribe.push({ status: 429, body: { error: 'rate_limited', message: 'Too many requests', code: 429 } });
      expect((await settle(uploadAudio(file))).message).toContain('Too many requests');
      expect((await settle(uploadAudio(file))).value).toMatchObject({ id: 'item-from-api' });
    });
  });

  it('forgets a stored file that the server just deleted for its size', async () => {
    const file = newFile();
    server.queues.complete.push({ status: 400, body: { error: 'invalid_upload_size', message: 'Uploaded object size does not match the presigned upload', code: 400 } });
    expect((await settle(uploadAudio(file))).message).toContain('size does not match');
    expect(server.callsTo('storage.test')).toHaveLength(1);

    expect((await settle(uploadAudio(file))).value).toMatchObject({ id: 'item-1' });
    expect(server.callsTo('complete').map((call) => (call.body as { object_key: string }).object_key)).toEqual(['audio/1.webm', 'audio/2.webm']);
  });

  it('says that nothing was sent when storage stays silent', async () => {
    const file = Object.defineProperty(newFile(), 'size', { value: MAX_API_FALLBACK_BYTES + 1 });
    server.queues.storage.push('silent');
    expect((await settle(uploadAudio(file))).message).toContain('Nothing was sent for a minute');
  });

  it('reports leaving during the transfer as leaving, not as a failed upload', async () => {
    const controller = new AbortController();
    server.queues.storage.push('silent');
    const outcome = uploadAudio(newFile(), undefined, controller.signal).catch((error: unknown) => error);
    await vi.advanceTimersByTimeAsync(500);
    controller.abort();
    expect(await outcome).toMatchObject({ name: 'AbortError' });
    expect(server.callsTo('/audio/transcribe')).toHaveLength(0);
  });

  it('stops waiting to confirm when the person leaves', async () => {
    const controller = new AbortController();
    server.queues.complete.push('network-error');
    const upload = uploadAudio(newFile(), undefined, controller.signal);
    const outcome = upload.catch((error: unknown) => error);
    await vi.advanceTimersByTimeAsync(500);
    controller.abort();
    await vi.runAllTimersAsync();
    expect(await outcome).toMatchObject({ name: 'AbortError' });
    expect(server.callsTo('complete')).toHaveLength(1);
  });

  describe('a recording made here', () => {
    it('stays on this device until the server has it', async () => {
      server.queues.storage.push(503);
      await settle(uploadRecording(recording));
      expect(deleteRecordingDraft).not.toHaveBeenCalled();
      await settle(uploadRecording(recording));
      expect(deleteRecordingDraft).toHaveBeenCalledWith('draft-1');
    });

    // A reload builds a new File from the saved blob, and the clock may have moved zones.
    it('is confirmed under its first name after a reload, not sent twice', async () => {
      server.queues.complete.push(...Array(5).fill('network-error'));
      await settle(uploadRecording(recording));
      const first = server.callsTo('complete')[0].body;
      const moved = { ...recording, createdAt: recording.createdAt + 3_600_000 };
      expect((await settle(uploadRecording(moved))).value).toMatchObject({ id: 'item-1' });
      expect(server.callsTo('complete').at(-1)?.body).toEqual(first);
      expect(server.callsTo('storage.test')).toHaveLength(1);
      expect(localStorage).toHaveLength(0);
    });

    it('stays one item when this device fails to delete its copy', async () => {
      vi.mocked(deleteRecordingDraft).mockRejectedValueOnce(new Error('Recording storage was interrupted.'));
      expect((await settle(uploadRecording(recording))).value).toMatchObject({ id: 'item-1' });

      // Still listed, so the person sends it again.
      expect((await settle(uploadRecording(recording))).value).toMatchObject({ id: 'item-1' });
      expect(server.callsTo('complete').map((call) => call.body)).toEqual(Array(2).fill(expect.objectContaining({ object_key: 'audio/1.webm' })));
      expect(server.callsTo('storage.test')).toHaveLength(1);
      expect(localStorage).toHaveLength(0);
    });

    it('is sent by one tab at a time', async () => {
      const held = new Set<string>();
      vi.stubGlobal('navigator', { locks: {
        request: async (name: string, _options: LockOptions, run: (lock: object | null) => Promise<unknown>) => {
          if (held.has(name)) return run(null);
          held.add(name);
          try { return await run({}); } finally { held.delete(name); }
        },
      } });
      const [first, second] = await Promise.all([settle(uploadRecording(recording)), settle(uploadRecording(recording))]);
      expect(first.value).toMatchObject({ id: 'item-1' });
      expect(second.message).toBe('This recording is already uploading in another tab.');
      expect(server.callsTo('storage.test')).toHaveLength(1);
      // Another recording has its own lock.
      await settle(uploadRecording({ ...recording, id: 'draft-2' }));
      expect(server.callsTo('storage.test')).toHaveLength(2);
    });

    it('is not sent from a page that still shows it after another tab added it', async () => {
      vi.mocked(isRecordingDraftGone).mockResolvedValue(true);
      expect((await settle(uploadRecording(recording))).message).toBe('This recording was already added or deleted in another tab.');
      expect(server.callsTo('')).toHaveLength(0);
      // One that exists only on the page was never in the device's storage.
      expect((await settle(uploadRecording(recording, undefined, undefined, false))).value).toMatchObject({ id: 'item-1' });
      vi.mocked(isRecordingDraftGone).mockResolvedValue(false);
    });

    it('is forgotten when the person deletes it', async () => {
      server.queues.complete.push(...Array(5).fill('network-error'));
      await settle(uploadRecording(recording));
      expect(localStorage).toHaveLength(1);
      await discardRecording('draft-1');
      expect(localStorage).toHaveLength(0);
      expect(deleteRecordingDraft).toHaveBeenCalledWith('draft-1');
    });
  });
});
