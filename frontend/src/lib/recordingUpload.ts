import type { AudioTranscription } from './api';
import { notifyLibraryActivityChanged } from './libraryActivityEvents';
import { recordingFileName, sendAudio, UploadStateError, type StoredUpload, type UploadMemory } from './mediaUpload';
import { deleteRecordingDraft, isRecordingDraftGone, type PendingRecording } from './recordingStore';

const STORED_KEY = 'mta_stored_recording_uploads';

type Entry = Partial<StoredUpload> & { triedAPI?: boolean };
type StoredById = Record<string, Entry>;

function readStored(): StoredById {
  try { return (JSON.parse(localStorage.getItem(STORED_KEY) ?? '{}') as StoredById | null) ?? {}; } catch { return {}; }
}

/** Storage can be blocked. The only loss is that a retry after a reload sends the file again. */
function updateStored(change: (stored: StoredById) => void): void {
  try {
    const stored = readStored();
    change(stored);
    if (Object.keys(stored).length > 0) localStorage.setItem(STORED_KEY, JSON.stringify(stored));
    else localStorage.removeItem(STORED_KEY);
  } catch { /* Blocked. */ }
}

/** Kept outside the page, so a reload, or a retry from Home, still finishes the same upload. */
function recordingUploadMemory(id: string): UploadMemory {
  return {
    recall: () => {
      const { objectKey, name } = readStored()[id] ?? {};
      return objectKey && name ? { objectKey, name } : null;
    },
    remember: (stored) => updateStored((all) => { all[id] = { ...all[id], ...stored }; }),
    forget: () => updateStored((all) => { delete all[id]; }),
    triedAPI: () => readStored()[id]?.triedAPI === true,
    setTriedAPI: (tried) => updateStored((all) => {
      if (tried) all[id] = { ...all[id], triedAPI: true };
      else delete all[id];
    }),
  };
}

/** Another tab added or deleted this recording, so this page's copy must not be sent. */
export class RecordingGoneError extends UploadStateError {
  constructor() {
    super('This recording was already added or deleted in another tab.');
  }
}

/** One tab at a time per recording. Browsers without Web Locks go straight ahead. */
async function withRecordingLock<T>(id: string, run: () => Promise<T>): Promise<T> {
  // TypeScript expects every browser to have it. Older ones, and pages served over plain HTTP, do not.
  if (!('locks' in navigator)) return run();
  return await navigator.locks.request(`mta-recording-upload:${id}`, { ifAvailable: true }, async (lock) => {
    if (!lock) throw new UploadStateError('This recording is already uploading in another tab.');
    return run();
  });
}

/**
 * Send a recording made in this browser. Its copy here is deleted only once the
 * server has it. `savedOnDevice` is false for a recording that exists only on the page.
 */
export function uploadRecording(
  recording: PendingRecording,
  onProgress?: (percent: number) => void,
  signal?: AbortSignal,
  savedOnDevice = true,
): Promise<AudioTranscription> {
  return withRecordingLock(recording.id, async () => {
    // The other tab may have finished before this one took the lock.
    if (savedOnDevice && await isRecordingDraftGone(recording.id)) throw new RecordingGoneError();
    const memory = recordingUploadMemory(recording.id);
    // The name holds local time. The server matches it to the first request, so a retry must not rebuild it in another time zone.
    const name = memory.recall()?.name ?? recordingFileName(recording.mimeType, recording.createdAt);
    const file = new File([recording.blob], name, { type: recording.blob.type || recording.mimeType });
    const transcription = await sendAudio(file, memory, onProgress, signal);
    await discardRecording(recording.id);
    notifyLibraryActivityChanged();
    return transcription;
  });
}

/**
 * Delete this device's copy, then what is remembered about its upload. If the copy
 * stays, so does the key: sending it again then finds the same item.
 */
export async function discardRecording(id: string): Promise<void> {
  try {
    await deleteRecordingDraft(id);
  } catch {
    return;
  }
  recordingUploadMemory(id).forget();
}
