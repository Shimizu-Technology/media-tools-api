import {
  completeAudioUpload,
  createTranscript,
  extractPDF,
  getErrorMessage,
  isAPIError,
  presignAudioUpload,
  StorageUnreachableError,
  transcribeAudio,
  uploadAudioToPresignedUrl,
  type AudioTranscription,
  type AudioUploadPresignResponse,
} from './api';
import { notifyLibraryActivityChanged } from './libraryActivityEvents';

export const AUDIO_EXTENSIONS = ['.mp3', '.wav', '.caf', '.m4a', '.mp4', '.mov', '.qta', '.aac', '.ogg', '.flac', '.webm'];
export const MAX_AUDIO_MB = 2048;
export const MAX_PDF_MB = 50;

export type FileKind = 'audio' | 'pdf';

function extension(name: string): string {
  const dot = name.lastIndexOf('.');
  return dot >= 0 ? name.slice(dot).toLowerCase() : '';
}

/** Which pipeline a chosen file belongs to, or why it cannot be added. */
export function classifyFile(file: Pick<File, 'name' | 'size'>): { kind: FileKind } | { error: string } {
  const ext = extension(file.name);
  if (ext === '.pdf') {
    return file.size > MAX_PDF_MB * 1024 * 1024 ? { error: `That PDF is ${(file.size / 1048576).toFixed(0)} MB. The limit is ${MAX_PDF_MB} MB.` } : { kind: 'pdf' };
  }
  if (AUDIO_EXTENSIONS.includes(ext)) {
    return file.size > MAX_AUDIO_MB * 1024 * 1024 ? { error: `That file is ${(file.size / 1073741824).toFixed(1)} GB. The limit is 2 GB.` } : { kind: 'audio' };
  }
  return { error: `Media Tools can't read ${ext ? `${ext} files` : 'that file'}. Choose audio, video, or a PDF.` };
}

/**
 * "Recording 2026-11-05 09.12.m4a", in local time. The server treats this
 * shape as a generated name and replaces it with a real title once the
 * transcript is ready; a name the person chose is never replaced.
 */
export function recordingFileName(mimeType: string, createdAt: number): string {
  const date = new Date(createdAt);
  const pad = (value: number) => String(value).padStart(2, '0');
  const stamp = `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}.${pad(date.getMinutes())}`;
  const normalized = mimeType.toLowerCase();
  const ext = normalized.includes('mp4') || normalized.includes('m4a') ? 'm4a' : normalized.includes('ogg') ? 'ogg' : 'webm';
  return `Recording ${stamp}.${ext}`;
}

/** True when a request was cancelled on purpose (the person left the page). */
export function isAbortError(error: unknown): boolean {
  return error instanceof DOMException && error.name === 'AbortError';
}

/** A file that reached storage but is not known to be an item yet. The server keeps it claimable for 7 days. */
export type StoredUpload = { objectKey: string; name: string };

/** Where an upload remembers its stored file, so trying again does not send it twice. */
export interface UploadMemory {
  recall(): StoredUpload | null;
  remember(stored: StoredUpload): void;
  forget(): void;
  /** Whether this file already had its one attempt through the API. */
  triedAPI(): boolean;
  setTriedAPI(tried: boolean): void;
}

const storedByFile = new WeakMap<File, StoredUpload>();
const triedAPIFiles = new WeakSet<File>();

function memoryFor(file: File): UploadMemory {
  return {
    recall: () => storedByFile.get(file) ?? null,
    remember: (stored) => { storedByFile.set(file, stored); },
    forget: () => { storedByFile.delete(file); },
    triedAPI: () => triedAPIFiles.has(file),
    setTriedAPI: (tried) => { if (tried) triedAPIFiles.add(file); else triedAPIFiles.delete(file); },
  };
}

/** Its message already says everything the person needs, so nothing is added in front. */
export class UploadStateError extends Error {}

/** The whole file is in storage; only the server's confirmation is missing. */
export class UnconfirmedUploadError extends UploadStateError {
  constructor(cause: unknown) {
    super('The file was sent, but Media Tools could not confirm it. Try again to finish. It will not be sent twice.', { cause });
    this.name = 'UnconfirmedUploadError';
  }
}

/** What to tell the person, with the reason when there is one. */
export function uploadFailureMessage(error: unknown): string {
  if (error instanceof UploadStateError) return error.message;
  if (isAPIError(error) && error.error === 'upload_already_completed') return 'This was already added. Look for it in your library.';
  // fetch reports every network failure as a TypeError with a browser-specific message.
  const reason = error instanceof TypeError ? 'The connection was lost. Check your internet connection.' : getErrorMessage(error);
  return `The upload did not finish: ${reason}`;
}

/**
 * A server that cannot take a direct upload at all gets the file through the API
 * (iOS has the same rule). In production that path is a proxy that gives up after
 * about 26 seconds, so a long file sent there always fails.
 */
function needsUploadThroughAPI(error: unknown): boolean {
  return isAPIError(error) && (error.code === 404 || error.error === 'storage_unavailable');
}

/**
 * Some networks reach Media Tools but block storage. A file this small can go
 * through the proxy instead: 10 MB needs about 3 Mbps to arrive within its 26
 * seconds, and is about ten minutes of speech recorded in a browser.
 */
export const MAX_API_FALLBACK_BYTES = 10 * 1024 * 1024;

/**
 * At most one attempt per file. If its answer is lost, the item may exist, and a
 * second attempt could add it twice.
 */
async function sendThroughAPIOnce(file: File, memory: UploadMemory, signal?: AbortSignal): Promise<AudioTranscription> {
  memory.setTriedAPI(true);
  try {
    return await transcribeAudio(file, signal);
  } catch (error) {
    if (signal?.aborted || isAbortError(error)) throw error;
    if (isUnanswered(error)) throw new UploadStateError('Media Tools did not answer in time. Check your library before you try again, because the file may have been added.', { cause: error });
    // A clear refusal added nothing, so a later try may come this way again.
    memory.setTriedAPI(false);
    throw error;
  }
}

// About half a minute in total: long enough for an API restart.
const CONFIRM_RETRY_DELAYS_MS = [1_000, 3_000, 9_000, 20_000];

/** A network error, a reply that was cut off, or a server error: the item may or may not exist. */
function isUnanswered(error: unknown): boolean {
  return !isAPIError(error) || error.code >= 500;
}

/**
 * The only answers that mean "send it again": storage does not have the file, the
 * server just deleted it for having the wrong size, or the server has neither an
 * upload nor an item for it. Anything less certain, such as storage_error, keeps
 * the stored file and asks again.
 */
function isStoredUploadGone(error: unknown): boolean {
  return isAPIError(error) && ['upload_not_found', 'invalid_upload_size', 'forbidden'].includes(error.error);
}

function wait(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(timer);
      reject(new DOMException('The upload was cancelled.', 'AbortError'));
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    if (signal?.aborted) onAbort();
    else signal?.addEventListener('abort', onAbort, { once: true });
  });
}

/** Safe to repeat: the server answers every request for one object key with the same item. */
async function confirmUpload(stored: StoredUpload, sizeBytes: number, signal?: AbortSignal): Promise<AudioTranscription> {
  for (let attempt = 0; ; attempt += 1) {
    try {
      return await completeAudioUpload({ object_key: stored.objectKey, original_name: stored.name, size_bytes: sizeBytes }, signal);
    } catch (error) {
      if (isAbortError(error) || signal?.aborted || !isUnanswered(error)) throw error;
      if (attempt >= CONFIRM_RETRY_DELAYS_MS.length) throw new UnconfirmedUploadError(error);
    }
    await wait(CONFIRM_RETRY_DELAYS_MS[attempt], signal);
  }
}

/** The caller forgets the stored file once nothing could send it again. */
export async function sendAudio(file: File, memory: UploadMemory, onProgress?: (percent: number) => void, signal?: AbortSignal): Promise<AudioTranscription> {
  const earlier = memory.recall();
  if (earlier) {
    onProgress?.(-1);
    try {
      return await confirmUpload(earlier, file.size, signal);
    } catch (error) {
      if (signal?.aborted || !isStoredUploadGone(error)) throw error;
      memory.forget();
    }
  }

  let presign: AudioUploadPresignResponse;
  try {
    presign = await presignAudioUpload(file, signal);
  } catch (error) {
    if (signal?.aborted || !needsUploadThroughAPI(error)) throw error;
    onProgress?.(-1);
    return transcribeAudio(file, signal);
  }
  try {
    await uploadAudioToPresignedUrl(presign.upload_url, file, { onProgress, signal });
  } catch (error) {
    if (signal?.aborted || !(error instanceof StorageUnreachableError) || earlier || file.size > MAX_API_FALLBACK_BYTES || memory.triedAPI()) throw error;
    onProgress?.(-1);
    return sendThroughAPIOnce(file, memory, signal);
  }
  const stored = { objectKey: presign.object_key, name: file.name };
  memory.remember(stored);
  onProgress?.(-1);
  try {
    return await confirmUpload(stored, file.size, signal);
  } catch (error) {
    // Sending again waits for the person, so a file that is refused every time cannot loop.
    if (isStoredUploadGone(error)) memory.forget();
    throw error;
  }
}

/**
 * Straight to storage with a presigned URL, then one request that turns the
 * stored file into an item. Progress is -1 whenever there is no percentage to
 * show. After a failure the caller still has the file and can call this again:
 * a file that already reached storage is only confirmed, not sent again.
 */
export async function uploadAudio(
  file: File,
  onProgress?: (percent: number) => void,
  signal?: AbortSignal,
): Promise<AudioTranscription> {
  const memory = memoryFor(file);
  const transcription = await sendAudio(file, memory, onProgress, signal);
  memory.forget();
  notifyLibraryActivityChanged();
  return transcription;
}

export async function addPDF(file: File, signal?: AbortSignal) {
  const extraction = await extractPDF(file, signal);
  notifyLibraryActivityChanged();
  return extraction;
}

export async function addVideoLink(url: string, signal?: AbortSignal) {
  const transcript = await createTranscript(url.trim(), signal);
  notifyLibraryActivityChanged();
  return transcript;
}

/** Loose check before sending: the server decides what it can extract. */
export function looksLikeURL(value: string): boolean {
  try {
    const url = new URL(value.trim());
    return url.protocol === 'https:' || url.protocol === 'http:';
  } catch {
    return false;
  }
}
