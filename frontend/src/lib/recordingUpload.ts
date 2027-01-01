import type { AudioTranscription } from './api';
import { recordingFileName, uploadAudio, type StoredUpload, type UploadMemory } from './mediaUpload';
import { deleteRecordingDraft, type PendingRecording } from './recordingStore';

const STORED_KEY = 'mta_stored_recording_uploads';

type StoredById = Record<string, StoredUpload>;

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
export function recordingUploadMemory(id: string): UploadMemory {
  return {
    recall: () => readStored()[id] ?? null,
    remember: (stored) => updateStored((all) => { all[id] = stored; }),
    forget: () => updateStored((all) => { delete all[id]; }),
  };
}

/** Send a recording made in this browser. Its copy here is deleted only once the server has it. */
export async function uploadRecording(recording: PendingRecording, onProgress?: (percent: number) => void, signal?: AbortSignal): Promise<AudioTranscription> {
  const memory = recordingUploadMemory(recording.id);
  // The name holds local time. The server matches it to the first request, so a retry must not rebuild it in another time zone.
  const name = memory.recall()?.name ?? recordingFileName(recording.mimeType, recording.createdAt);
  const file = new File([recording.blob], name, { type: recording.blob.type || recording.mimeType });
  const transcription = await uploadAudio(file, onProgress, signal, memory);
  await deleteRecordingDraft(recording.id).catch(() => undefined);
  return transcription;
}

/** The person deleted this recording on purpose. */
export async function discardRecording(id: string): Promise<void> {
  recordingUploadMemory(id).forget();
  await deleteRecordingDraft(id).catch(() => undefined);
}
