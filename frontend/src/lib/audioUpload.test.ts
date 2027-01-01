// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { uploadAudio, uploadFailureMessage } from './mediaUpload';
import { discardRecording, uploadRecording } from './recordingUpload';
import { deleteRecordingDraft, type PendingRecording } from './recordingStore';
import { installUploadServer } from './testUploadServer';

vi.mock('./recordingStore', () => ({ deleteRecordingDraft: vi.fn().mockResolvedValue(undefined) }));

const newFile = () => new File(['audio'], 'lecture.m4a', { type: 'audio/mp4' });
const serverDown = { status: 503, body: { error: 'database_unavailable', message: 'Please try again shortly', code: 503 } };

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

  it('never sends the file through the API when storage, the network or the server fails', async () => {
    server.queues.storage.push('network-error');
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
    const recording: PendingRecording = { id: 'draft-1', blob: new Blob(['audio'], { type: 'audio/webm' }), mimeType: 'audio/webm', durationSeconds: 5, createdAt: 1_790_000_000_000 };

    it('stays on this device until the server has it', async () => {
      server.queues.storage.push('network-error');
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
