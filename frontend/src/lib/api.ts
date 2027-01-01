/**
 * API client for the Media Tools API.
 * 
 * In development, Vite proxies /api requests to localhost:8080.
 * In production the same-origin /api path is proxied to the backend by Netlify.
 */
import {
  getAuthHeadersAsync,
  getAuthUploadHeadersAsync,
} from './apiAuth';
import { notifyLibraryActivityChanged } from './libraryActivityEvents';
import { isWebSessionActive, localApiKeyMode, renewWebSession, setConnectionDegraded, setWebSessionActive } from './webSession';

// Cookie sessions need the same origin, so production always uses the relative
// path (Netlify proxies it to the API). A separate API host is a local
// API-key development convenience only.
const API_BASE = localApiKeyMode && import.meta.env.VITE_API_URL
  ? `${import.meta.env.VITE_API_URL}/api/v1`
  : '/api/v1';

// ── Types ──

export interface Transcript {
  id: string;
  youtube_url: string;
  youtube_id: string;
  title: string;
  channel_name: string;
  duration: number;
  language: string;
  transcript_text: string;
  word_count: number;
  status: 'pending' | 'processing' | 'completed' | 'failed';
  error_message?: string;
  created_at: string;
  updated_at: string;
}

export interface Summary {
  id: string;
  transcript_id: string;
  model_used: string;
  prompt_used: string;
  summary_text: string;
  key_points: string[];
  length: string;
  style: string;
	content_type?: string;
	status: 'pending' | 'processing' | 'completed' | 'failed';
	error_message?: string;
  evidence?: SummaryEvidence;
  created_at: string;
	updated_at: string;
}

export type ChatItemType = 'transcript' | 'audio' | 'pdf' | 'collection';

export interface ChatSession {
  id: string;
  transcript_id?: string;
  item_type: ChatItemType;
  item_id: string;
  api_key_id?: string;
  created_at: string;
  updated_at: string;
}

export interface ChatMessage {
  id: string;
  session_id: string;
  role: 'user' | 'assistant';
  content: string;
  model_used?: string;
  citations?: Citation[];
  created_at: string;
  /** Out of date because nobody knows which transcripts it used, not because one changed. */
  source_untracked?: boolean;
}

export interface Citation {
  segment_id: string;
  item_type: 'transcript' | 'audio' | 'pdf';
  item_id: string;
  item_title?: string;
  start_ms?: number;
  end_ms?: number;
  page_number?: number;
}

export interface SummaryEvidence {
  summary?: Citation[];
  key_points?: Citation[][];
  action_items?: Citation[][];
  decisions?: Citation[][];
  topics?: Citation[][];
}

export interface MediaSegment {
  id: string;
  item_type: 'transcript' | 'audio' | 'pdf';
  item_id: string;
  ordinal: number;
  start_ms?: number;
  end_ms?: number;
  page_number?: number;
  text: string;
  created_at: string;
}

export interface ChatResponse {
  session: ChatSession;
  messages: ChatMessage[];
  /** Questions and answers that cannot be relied on as current any more. */
  superseded_messages?: ChatMessage[];
}

export type AIContentReportTargetType = 'chat_message' | 'transcript_summary' | 'audio_summary';

export type AIContentReportCategory =
  | 'dangerous'
  | 'hate_or_harassment'
  | 'sexual'
  | 'privacy'
  | 'deceptive'
  | 'other';

export interface AIContentReportReceipt {
  id: string;
  status: string;
  already_reported: boolean;
}

export interface APIKey {
  id: string;
  key_prefix: string;
  name: string;
  active: boolean;
  rate_limit: number;
  user_id?: string;
  created_at: string;
  last_used_at?: string;
  raw_key?: string;
  // Empty for a classic key; scoped agent keys list what they may do.
  scopes?: string[];
}

export interface AgentActivity {
  id: string;
  api_key_id?: string;
  api_key_name: string;
  method: string;
  route: string;
  item_type?: string;
  item_id?: string;
  status_code: number;
  created_at: string;
}

export interface PaginatedResponse<T> {
  data: T[];
  page: number;
  per_page: number;
  total_items: number;
  total_pages: number;
}

export interface HealthResponse {
  status: string;
  version: string;
  database: string;
  workers: number;
  password_auth_enabled: boolean;
}

/**
 * Standard API error response from the backend.
 * All API endpoints return this format on error.
 */
export interface APIError {
  /** Error type identifier (e.g., "not_found", "invalid_request") */
  error: string;
  /** Human-readable error message */
  message: string;
  /** HTTP status code */
  code: number;
  /** Server-provided delay before a rate-limited request should be retried. */
  retry_after_seconds?: number;
}

/**
 * Type guard to check if an error is an APIError.
 */
export function isAPIError(err: unknown): err is APIError {
  return (
    typeof err === 'object' &&
    err !== null &&
    'error' in err &&
    'message' in err &&
    'code' in err
  );
}

/**
 * Safely extract error message from any error type.
 */
export function getErrorMessage(err: unknown): string {
  if (isAPIError(err)) {
    return err.message;
  }
  if (err instanceof Error) {
    return err.message;
  }
  if (typeof err === 'string') {
    return err;
  }
  return 'An unexpected error occurred';
}

const SUMMARY_ERROR_FALLBACK = "We couldn't generate the AI summary. Please try again.";

/**
 * Older jobs may contain a raw upstream provider payload. Never render those
 * payloads: they can include account links, request metadata, and identifiers.
 */
export function getSummaryErrorMessage(message?: string): string {
  const value = message?.trim();
  if (!value) return SUMMARY_ERROR_FALLBACK;

  const looksLikeProviderPayload =
    value.length > 320 ||
    /openrouter|provider_name|previous_errors|user_id|max_tokens|settings\/credits|\{\s*"?error/i.test(value);

  return looksLikeProviderPayload ? SUMMARY_ERROR_FALLBACK : value;
}

/**
 * Common error codes returned by the API.
 */
export const ErrorCodes = {
  INVALID_REQUEST: 'invalid_request',
  UNAUTHORIZED: 'unauthorized',
  FORBIDDEN: 'forbidden',
  NOT_FOUND: 'not_found',
  CONFLICT: 'conflict',
  RATE_LIMIT_EXCEEDED: 'rate_limit_exceeded',
  SERVER_ERROR: 'server_error',
  DATABASE_ERROR: 'database_error',
  SERVICE_UNAVAILABLE: 'service_unavailable',
} as const;

export type ErrorCode = typeof ErrorCodes[keyof typeof ErrorCodes];

export interface Batch {
  id: string;
  status: 'pending' | 'processing' | 'completed' | 'failed';
  total_count: number;
  completed_count: number;
  failed_count: number;
  created_at: string;
  updated_at: string;
}

export interface BatchResponse {
  batch: Batch;
  transcripts: Transcript[];
}

export type AudioContentType = 'general' | 'phone_call' | 'meeting' | 'voice_memo' | 'interview' | 'lecture';

export interface OmittedAudioRange {
  start: number;
  end: number;
  reason?: string;
  /** Silence: no words were heard. Uncertain: words failed quality checks. Absent on older recordings. */
  kind?: 'silence' | 'uncertain';
}

export interface TranscriptCoverage {
  status: 'complete' | 'partial' | 'unknown';
  is_partial: boolean;
  warning?: string;
  missing_ranges: OmittedAudioRange[];
  missing_count: number;
  detail_path?: string;
}

export interface AudioTranscription {
  id: string;
  title?: string;
  filename: string;
  original_name: string;
  audio_s3_key?: string;
  audio_s3_status?: string;
  audio_s3_size?: number;
  processing_stage?: string;
  processing_progress?: number;
  retry_count?: number;
  duration: number;
  language: string;
  transcript_text: string;
  formatted_transcript_text: string;
  formatting_status: 'none' | 'pending' | 'processing' | 'completed' | 'failed' | 'skipped';
  formatting_model?: string;
  formatting_version?: string;
  formatting_error_message?: string;
  word_count: number;
  status: 'pending' | 'processing' | 'completed' | 'failed';
  error_message?: string;
  quality_warning?: string;
  omitted_ranges?: OmittedAudioRange[];
  coverage?: TranscriptCoverage;
  content_type: AudioContentType;
  summary_text?: string;
  key_points: string[];
  action_items: string[];
  decisions: string[];
  /** 200 integers from 0 to 100, real audio peaks. Absent until the server has them. */
  waveform?: number[];
  summary_model?: string;
  summary_length: 'short' | 'medium' | 'detailed';
  summary_status: 'none' | 'pending' | 'processing' | 'completed' | 'failed' | 'skipped';
  summary_evidence?: SummaryEvidence;
  summary_error_message?: string;
  source_revision?: number;
  created_at: string;
}

export interface AudioPlaybackResponse {
  url: string;
  expires_in: string;
}

export interface AudioUploadPresignResponse {
  upload_url: string;
  object_key: string;
  stored_name: string;
  upload_id: string;
  expires_in: string;
}

export interface AudioOpsHealth {
  queue_size: number;
  worker_count: number;
  pending: number;
  processing: number;
  failed: number;
  completed: number;
  created_last24h: number;
  timestamp: string;
}

export interface AIContentReport {
  id: string;
  target_type: AIContentReportTargetType;
  target_id: string;
  subject_type: ChatItemType;
  subject_id: string;
  category: AIContentReportCategory;
  details?: string;
  content_snapshot: Record<string, unknown>;
  status: 'open' | 'reviewing' | 'resolved' | 'dismissed';
  admin_note?: string;
  created_at: string;
  updated_at: string;
}

export interface PDFExtraction {
  id: string;
  filename: string;
  original_name: string;
  page_count: number;
  text_content: string;
  word_count: number;
  status: 'completed' | 'failed';
  error_message?: string;
  created_at: string;
}

export interface User {
  id: string;
  email: string;
  name: string;
  email_verified?: boolean;
  created_at: string;
}

export interface Webhook {
  id: string;
  url: string;
  events: string[];
  active: boolean;
  created_at: string;
  secret?: string;
}

export interface WebhookDelivery {
  id: string;
  webhook_id: string;
  event: string;
  status: 'pending' | 'success' | 'failed';
  attempts: number;
  last_error?: string;
  response_code: number;
  created_at: string;
  delivered_at?: string;
}

export interface LibraryItem {
  id: string;
  item_type: 'youtube' | 'audio' | 'pdf';
  title: string;
  canonical_title?: string;
  audio_retry_blocked?: boolean;
  subtitle: string;
  status: string;
  word_count: number;
  duration: number;
  page_count: number;
  summary_status: string;
  quality_warning?: string;
  omitted_ranges?: OmittedAudioRange[];
  coverage?: TranscriptCoverage;
  favorite: boolean;
  archived: boolean;
  tags: string[];
  created_at: string;
  /** Up to 200 plain-text characters. Omitted when there is no text yet. */
  excerpt?: string;
  /** 32 integers from 0 to 100, audio only. Absent until the server has them. */
  waveform?: number[];
  /** Oldest first. Absent from servers that predate it; rows show the first. */
  collections?: LibraryItemCollection[];
}

export interface LibraryItemCollection {
  id: string;
  name: string;
  color?: string;
}

export interface LibraryPreferences {
  favorite: boolean;
  archived: boolean;
  tags: string[];
}

export interface LibraryStats {
  total: number;
  pending: number;
  processing: number;
  completed: number;
  failed: number;
  videos: number;
  audio: number;
  pdfs: number;
}

export type ExportFormat = 'txt' | 'md' | 'srt' | 'json';

// ── Helpers ──

async function getHeaders(): Promise<Record<string, string>> {
  return getAuthHeadersAsync();
}

async function getUploadHeaders(): Promise<Record<string, string>> {
  return getAuthUploadHeadersAsync();
}

/**
 * Every API call goes through here. A rejected session cookie is renewed once
 * and the request replayed. Only an explicit "invalid session" answer signs the
 * browser out: a network failure, 5xx or throttled renewal keeps the session and
 * marks the connection degraded so the UI can offer a retry.
 */
export async function fetchWithAuth(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const response = await trackedFetch(input, init);
  if (response.status !== 401 || !isWebSessionActive()) return response;
  const renewal = await renewWebSession();
  if (renewal === 'renewed') return trackedFetch(input, init);
  if (renewal === 'retry') {
    setConnectionDegraded(true);
    return retryWebSessionResponse();
  }
  setWebSessionActive(false);
  return response;
}

async function trackedFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  let response: Response;
  try {
    response = await fetch(input, init);
  } catch (error) {
    // Leaving a page cancels its requests on purpose; that is not an outage.
    if (!(error instanceof DOMException && error.name === 'AbortError')) setConnectionDegraded(true);
    throw error;
  }
  setConnectionDegraded(await isOutageResponse(response));
  return response;
}

/**
 * A gateway error or an error page from the proxy means the API is unreachable.
 * A 503 the API itself sent about one feature (for example "transcription is
 * not configured") is a normal answer and must not look like an outage.
 */
async function isOutageResponse(response: Response): Promise<boolean> {
  if (response.status === 502 || response.status === 504) return true;
  if (response.status !== 503) return false;
  const body = await response.clone().json().catch(() => null) as { error?: string } | null;
  return !body?.error || body.error === 'authentication_unavailable';
}

function retryWebSessionResponse(): Response {
  return new Response(JSON.stringify({
    error: 'authentication_unavailable',
    message: 'Could not renew session; retry',
    code: 503,
  }), {
    status: 503,
    headers: { 'Content-Type': 'application/json' },
  });
}

function getAPIKeyHeaders(): Record<string, string> {
  const headers: Record<string, string> = { 'Content-Type': 'application/json' };
  const apiKey = localApiKeyMode ? localStorage.getItem('mta_api_key') : null;
  if (apiKey) headers['X-API-Key'] = apiKey;
  return headers;
}

async function handleResponse<T>(response: Response): Promise<T> {
  if (!response.ok) {
    const error: APIError = await response.json().catch(() => ({
      error: 'unknown',
      message: `HTTP ${response.status}: ${response.statusText}`,
      code: response.status,
    }));
    // A body from a proxy or an older route may omit the numeric code.
    if (typeof error.code !== 'number') error.code = response.status;
    const retryAfter = Number.parseInt(response.headers.get('Retry-After') || '', 10);
    if (Number.isFinite(retryAfter) && retryAfter > 0) {
      error.retry_after_seconds = retryAfter;
    }
    throw error;
  }
  return response.json();
}

async function handleActivityResponse<T>(response: Response): Promise<T> {
  const result = await handleResponse<T>(response);
  notifyLibraryActivityChanged();
  return result;
}

// ── Health ──

export async function getHealth(): Promise<HealthResponse> {
  const res = await fetchWithAuth(`${API_BASE}/health`);
  return handleResponse<HealthResponse>(res);
}

// ── API Keys ──

export async function getCurrentUser(): Promise<User> {
  const res = await fetchWithAuth(`${API_BASE}/auth/me`, { headers: await getHeaders() });
  return handleResponse<User>(res);
}

export interface AccountDeletionResponse {
  status: 'pending' | 'processing';
  requested_at: string;
  cleanup_after: string;
}

export async function deleteAccount(confirmation: 'DELETE', currentPassword?: string): Promise<AccountDeletionResponse> {
  const res = await fetchWithAuth(`${API_BASE}/account`, {
    method: 'DELETE',
    headers: await getHeaders(),
    body: JSON.stringify(currentPassword ? { confirmation, current_password: currentPassword } : { confirmation }),
  });
  return handleResponse<AccountDeletionResponse>(res);
}

export async function listAPIKeys(): Promise<APIKey[]> {
  const res = await fetchWithAuth(`${API_BASE}/keys`, { headers: await getHeaders() });
  return handleResponse<APIKey[]>(res);
}

export async function createUserAPIKey(name: string, scopes?: string[]): Promise<APIKey> {
  const res = await fetchWithAuth(`${API_BASE}/user/keys`, {
    method: 'POST',
    headers: await getHeaders(),
    body: JSON.stringify(scopes && scopes.length > 0 ? { name, scopes } : { name }),
  });
  return handleResponse<APIKey>(res);
}

export async function listAgentActivity(limit = 50): Promise<AgentActivity[]> {
  const res = await fetchWithAuth(`${API_BASE}/user/agent-activity?limit=${limit}`, { headers: await getHeaders() });
  return handleResponse<AgentActivity[]>(res);
}

export async function revokeAPIKey(id: string): Promise<void> {
  const res = await fetchWithAuth(`${API_BASE}/keys/${id}`, { method: 'DELETE', headers: await getHeaders() });
  if (!res.ok) {
    const error: APIError = await res.json().catch(() => ({
      error: 'unknown', message: `HTTP ${res.status}: ${res.statusText}`, code: res.status,
    }));
    throw error;
  }
}

export async function createAPIKey(name: string, options?: { rateLimit?: number; adminKey?: string }): Promise<APIKey> {
  const headers: Record<string, string> = { 'Content-Type': 'application/json' };
  if (options?.adminKey) {
    headers['X-Admin-Key'] = options.adminKey;
  }
  const res = await fetchWithAuth(`${API_BASE}/keys`, {
    method: 'POST',
    headers,
    body: JSON.stringify({ name, rate_limit: options?.rateLimit }),
  });
  return handleResponse<APIKey>(res);
}

// ── Transcripts ──

export async function createTranscript(url: string, signal?: AbortSignal): Promise<Transcript> {
  const res = await fetchWithAuth(`${API_BASE}/transcripts`, {
    method: 'POST',
    headers: await getHeaders(),
    body: JSON.stringify({ url }),
    signal,
  });
  return handleActivityResponse<Transcript>(res);
}

export async function getTranscript(id: string): Promise<Transcript> {
  const res = await fetchWithAuth(`${API_BASE}/transcripts/${id}`, { headers: await getHeaders() });
  return handleResponse<Transcript>(res);
}

export async function listTranscripts(params?: {
  page?: number;
  per_page?: number;
  status?: string;
  search?: string;
}): Promise<PaginatedResponse<Transcript>> {
  const searchParams = new URLSearchParams();
  if (params?.page) searchParams.set('page', String(params.page));
  if (params?.per_page) searchParams.set('per_page', String(params.per_page));
  if (params?.status) searchParams.set('status', params.status);
  if (params?.search) searchParams.set('search', params.search);
  const res = await fetchWithAuth(`${API_BASE}/transcripts?${searchParams}`, { headers: await getHeaders() });
  return handleResponse<PaginatedResponse<Transcript>>(res);
}

// ── Chat (MTA-27) ──

function getChatPath(itemType: ChatItemType, itemId: string): string {
  switch (itemType) {
    case 'audio':
      return `${API_BASE}/audio/transcriptions/${itemId}/chat`;
    case 'pdf':
      return `${API_BASE}/pdf/extractions/${itemId}/chat`;
    case 'collection':
      return `${API_BASE}/collections/${itemId}/chat`;
    case 'transcript':
    default:
      return `${API_BASE}/transcripts/${itemId}/chat`;
  }
}

export async function getChat(itemType: ChatItemType, itemId: string): Promise<ChatResponse> {
  const res = await fetchWithAuth(getChatPath(itemType, itemId), { headers: await getHeaders() });
  return handleResponse<ChatResponse>(res);
}

export async function sendChatMessage(
  itemType: ChatItemType,
  itemId: string,
  message: string,
  options?: { model?: string }
): Promise<ChatResponse> {
  const res = await fetchWithAuth(getChatPath(itemType, itemId), {
    method: 'POST',
    headers: await getHeaders(),
    body: JSON.stringify({ message, model: options?.model }),
  });
  return handleResponse<ChatResponse>(res);
}

export async function reportAIContent(input: {
  targetType: AIContentReportTargetType;
  targetId: string;
  category: AIContentReportCategory;
  details?: string;
}): Promise<AIContentReportReceipt> {
  const res = await fetchWithAuth(`${API_BASE}/ai-content-reports`, {
    method: 'POST',
    headers: await getHeaders(),
    body: JSON.stringify({
      target_type: input.targetType,
      target_id: input.targetId,
      category: input.category,
      details: input.details,
    }),
  });
  return handleResponse<AIContentReportReceipt>(res);
}

export async function deleteTranscript(id: string): Promise<void> {
  const res = await fetchWithAuth(`${API_BASE}/transcripts/${id}`, { method: 'DELETE', headers: await getHeaders() });
  if (!res.ok && res.status !== 404) {
    const error: APIError = await res.json().catch(() => ({
      error: 'unknown', message: `HTTP ${res.status}: ${res.statusText}`, code: res.status,
    }));
    throw error;
  }
}

// ── Summaries ──

export async function createSummary(
  transcriptId: string,
  options?: { length?: string; style?: string; model?: string }
): Promise<{ message: string; summary_id: string; transcript_id: string }> {
  const res = await fetchWithAuth(`${API_BASE}/summaries`, {
    method: 'POST',
    headers: await getHeaders(),
    body: JSON.stringify({ transcript_id: transcriptId, ...options }),
  });
  return handleActivityResponse(res);
}

export async function getSummaries(transcriptId: string): Promise<Summary[]> {
  const res = await fetchWithAuth(`${API_BASE}/transcripts/${transcriptId}/summaries`, { headers: await getHeaders() });
  return handleResponse<Summary[]>(res);
}

// ── Batch Processing ──

export async function createBatch(urls: string[]): Promise<BatchResponse> {
  const res = await fetchWithAuth(`${API_BASE}/transcripts/batch`, {
    method: 'POST',
    headers: await getHeaders(),
    body: JSON.stringify({ urls }),
  });
  return handleActivityResponse<BatchResponse>(res);
}

export async function getBatch(batchId: string): Promise<BatchResponse> {
  const res = await fetchWithAuth(`${API_BASE}/batches/${batchId}`, { headers: await getHeaders() });
  return handleResponse<BatchResponse>(res);
}

// ── Export ──

export function getExportUrl(transcriptId: string, format: ExportFormat): string {
  return `${API_BASE}/transcripts/${transcriptId}/export?format=${format}`;
}

const EXPORT_ERROR_FALLBACK = "Couldn't export this file right now. Please try again.";

function defaultExportErrorMessage(status?: number): string {
  if (status === 401 || status === 403) {
    return "You don't have permission to export this file. Sign in again and try once more.";
  }
  if (status === 404) {
    return 'This item is no longer available to export. Reload the page and try again.';
  }
  if (status === 429) {
    return 'Too many export requests right now. Wait a moment and try again.';
  }
  return EXPORT_ERROR_FALLBACK;
}

/**
 * Returns a safe, user-readable export error message from the server when
 * available, falling back to an actionable default if the response is empty,
 * HTML, or looks like an internal/provider payload.
 */
export function getExportErrorMessage(message?: string, status?: number): string {
  const value = message?.trim();
  if (!value) return defaultExportErrorMessage(status);

  const looksUnsafe =
    value.length > 240 ||
    /<[a-z!/]/i.test(value) ||
    /^HTTP\s+\d+/i.test(value) ||
    /^Export failed:\s*$/i.test(value) ||
    /openrouter|provider_name|previous_errors|user_id|goroutine|sqlstate|pq:|traceback|\{\s*"?error/i.test(value);

  return looksUnsafe ? defaultExportErrorMessage(status) : value;
}

async function parseExportError(res: Response): Promise<APIError> {
  const body = await res.json().catch(() => null) as Partial<APIError> | null;
  const rawMessage = typeof body?.message === 'string' ? body.message : undefined;
  return {
    error: typeof body?.error === 'string' && body.error.trim() ? body.error : 'export_failed',
    message: getExportErrorMessage(rawMessage, res.status),
    code: typeof body?.code === 'number' ? body.code : res.status,
  };
}

export async function downloadExport(transcriptId: string, format: ExportFormat): Promise<Blob> {
  const res = await fetchWithAuth(getExportUrl(transcriptId, format), { headers: await getHeaders() });
  if (!res.ok) throw await parseExportError(res);
  return res.blob();
}

// ── Audio Transcription (MTA-16) ──

export async function transcribeAudio(file: File, signal?: AbortSignal): Promise<AudioTranscription> {
  const formData = new FormData();
  formData.append('file', file);
  const res = await fetchWithAuth(`${API_BASE}/audio/transcribe`, {
    method: 'POST', headers: await getUploadHeaders(), body: formData, signal,
  });
  return handleActivityResponse<AudioTranscription>(res);
}

export async function presignAudioUpload(file: File, signal?: AbortSignal): Promise<AudioUploadPresignResponse> {
  const res = await fetchWithAuth(`${API_BASE}/audio/uploads/presign`, {
    method: 'POST',
    headers: await getHeaders(),
    body: JSON.stringify({
      filename: file.name,
      content_type: file.type || 'application/octet-stream',
      size_bytes: file.size,
    }),
    signal,
  });
  return handleResponse<AudioUploadPresignResponse>(res);
}

/** Storage gave no answer, and the browser had not sent the whole file, so storage cannot have kept it. */
export class StorageUnreachableError extends Error {}

export function uploadAudioToPresignedUrl(
  url: string,
  file: File,
  options: {
    onProgress?: (percent: number) => void;
    stallTimeoutMs?: number;
    signal?: AbortSignal;
  } = {}
): Promise<void> {
  const stallTimeoutMs = options.stallTimeoutMs ?? 60000;

  return new Promise((resolve, reject) => {
    if (options.signal?.aborted) {
      reject(new DOMException('The upload was cancelled.', 'AbortError'));
      return;
    }
    const xhr = new XMLHttpRequest();
    let settled = false;
    let sentEverything = false;
    let stallTimer: ReturnType<typeof setTimeout> | null = null;

    const finish = (err?: Error) => {
      if (settled) return;
      settled = true;
      if (stallTimer) clearTimeout(stallTimer);
      options.signal?.removeEventListener('abort', onAbort);
      if (err) {
        reject(err);
      } else {
        resolve();
      }
    };

    // A cancelled upload is reported as an abort, not as a storage failure to retry.
    // xhr.abort() runs onabort before it returns, so the reason has to be given first.
    const onAbort = () => {
      finish(new DOMException('The upload was cancelled.', 'AbortError'));
      xhr.abort();
    };
    options.signal?.addEventListener('abort', onAbort);

    const resetStallTimer = () => {
      if (stallTimer) clearTimeout(stallTimer);
      stallTimer = setTimeout(() => {
        finish(new StorageUnreachableError('Nothing was sent for a minute, so the upload stopped. Check your connection.'));
        xhr.abort();
      }, stallTimeoutMs);
    };

    xhr.upload.onprogress = (event) => {
      if (event.lengthComputable && event.total > 0) {
        const percent = Math.round((event.loaded / event.total) * 100);
        options.onProgress?.(percent);
        if (event.loaded >= event.total) {
          sentEverything = true;
          if (stallTimer) clearTimeout(stallTimer);
          stallTimer = null;
          return;
        }
      }
      resetStallTimer();
    };

    xhr.onload = () => {
      if (xhr.status >= 200 && xhr.status < 300) {
        options.onProgress?.(100);
        finish();
      } else {
        finish(new Error(`Storage did not accept the file (error ${xhr.status}).`));
      }
    };
    xhr.onerror = () => {
      const message = 'The connection was lost. Check your internet connection.';
      finish(sentEverything ? new Error(message) : new StorageUnreachableError(message));
    };
    xhr.onabort = () => finish(new Error('The upload was interrupted.'));

    xhr.open('PUT', url);
    xhr.setRequestHeader('Content-Type', file.type || 'application/octet-stream');
    resetStallTimer();
    xhr.send(file);
  });
}

export async function completeAudioUpload(params: {
  object_key: string;
  original_name: string;
  size_bytes: number;
}, signal?: AbortSignal): Promise<AudioTranscription> {
  const res = await fetchWithAuth(`${API_BASE}/audio/uploads/complete`, {
    method: 'POST',
    headers: await getHeaders(),
    body: JSON.stringify(params),
    signal,
  });
  return handleActivityResponse<AudioTranscription>(res);
}

export async function getAudioTranscription(id: string): Promise<AudioTranscription> {
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions/${id}`, { headers: await getHeaders() });
  return handleResponse<AudioTranscription>(res);
}

export async function renameAudioTranscription(id: string, name: string): Promise<AudioTranscription> {
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions/${id}`, {
    method: 'PATCH',
    headers: await getHeaders(),
    body: JSON.stringify({ name, canonical_name: name }),
  });
  return handleResponse<AudioTranscription>(res);
}

export async function retryAudioTranscription(id: string): Promise<AudioTranscription> {
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions/${id}/retry`, {
    method: 'POST',
    headers: await getHeaders(),
  });
  return handleActivityResponse<AudioTranscription>(res);
}

export async function formatAudioTranscript(id: string): Promise<AudioTranscription> {
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions/${id}/format`, {
    method: 'POST',
    headers: await getHeaders(),
  });
  return handleActivityResponse<AudioTranscription>(res);
}

export async function cancelAudioTranscription(id: string): Promise<AudioTranscription> {
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions/${id}/cancel`, {
    method: 'POST',
    headers: await getHeaders(),
  });
  return handleActivityResponse<AudioTranscription>(res);
}

export async function getAudioPlaybackUrl(id: string): Promise<AudioPlaybackResponse> {
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions/${id}/audio`, { headers: await getHeaders() });
  return handleResponse<AudioPlaybackResponse>(res);
}

export async function getAudioOpsHealth(): Promise<AudioOpsHealth> {
  const res = await fetchWithAuth(`${API_BASE}/ops/audio/health`, { headers: getAPIKeyHeaders() });
  return handleResponse<AudioOpsHealth>(res);
}

export async function getAIContentReports(): Promise<{ data: AIContentReport[] }> {
  const res = await fetchWithAuth(`${API_BASE}/ops/ai-content-reports`, { headers: await getHeaders() });
  return handleResponse<{ data: AIContentReport[] }>(res);
}

export async function updateAIContentReport(
  id: string,
  status: 'reviewing' | 'resolved' | 'dismissed',
  adminNote = '',
): Promise<AIContentReport> {
  const res = await fetchWithAuth(`${API_BASE}/ops/ai-content-reports/${id}`, {
    method: 'PATCH',
    headers: await getHeaders(),
    body: JSON.stringify({ status, admin_note: adminNote }),
  });
  return handleResponse<AIContentReport>(res);
}

export async function listAudioTranscriptions(params?: {
  status?: 'active' | AudioTranscription['status'];
}): Promise<AudioTranscription[]> {
  const searchParams = new URLSearchParams();
  if (params?.status) searchParams.set('status', params.status);
  const query = searchParams.size > 0 ? `?${searchParams}` : '';
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions${query}`, { headers: await getHeaders() });
  return handleResponse<AudioTranscription[]>(res);
}

export async function deleteAudioTranscription(id: string): Promise<void> {
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions/${id}`, { method: 'DELETE', headers: await getHeaders() });
  if (!res.ok && res.status !== 404) {
    const error: APIError = await res.json().catch(() => ({
      error: 'unknown', message: `HTTP ${res.status}: ${res.statusText}`, code: res.status,
    }));
    throw error;
  }
}

// MTA-22: Summarize an audio transcription
export async function summarizeAudio(
  id: string,
  options?: { content_type?: AudioContentType; model?: string; length?: string }
): Promise<AudioTranscription> {
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions/${id}/summarize`, {
    method: 'POST',
    headers: await getHeaders(),
    body: JSON.stringify(options || {}),
  });
  return handleActivityResponse<AudioTranscription>(res);
}

// MTA-25: Search audio transcriptions
export async function searchAudioTranscriptions(params?: {
  q?: string;
  content_type?: string;
  page?: number;
  per_page?: number;
}): Promise<PaginatedResponse<AudioTranscription>> {
  const searchParams = new URLSearchParams();
  if (params?.q) searchParams.set('q', params.q);
  if (params?.content_type) searchParams.set('content_type', params.content_type);
  if (params?.page) searchParams.set('page', String(params.page));
  if (params?.per_page) searchParams.set('per_page', String(params.per_page));
  const res = await fetchWithAuth(`${API_BASE}/audio/transcriptions/search?${searchParams}`, { headers: await getHeaders() });
  return handleResponse<PaginatedResponse<AudioTranscription>>(res);
}

// MTA-26: Export audio transcription
export function getAudioExportUrl(id: string, format: 'txt' | 'md' | 'json'): string {
  return `${API_BASE}/audio/transcriptions/${id}/export?format=${format}`;
}

export async function downloadAudioExport(id: string, format: 'txt' | 'md' | 'json'): Promise<Blob> {
  const res = await fetchWithAuth(getAudioExportUrl(id, format), { headers: await getHeaders() });
  if (!res.ok) throw await parseExportError(res);
  return res.blob();
}

// ── PDF Extraction (MTA-17) ──

export async function extractPDF(file: File, signal?: AbortSignal): Promise<PDFExtraction> {
  const formData = new FormData();
  formData.append('file', file);
  const res = await fetchWithAuth(`${API_BASE}/pdf/extract`, {
    method: 'POST', headers: await getUploadHeaders(), body: formData, signal,
  });
  return handleResponse<PDFExtraction>(res);
}

export async function getPDFExtraction(id: string): Promise<PDFExtraction> {
  const res = await fetchWithAuth(`${API_BASE}/pdf/extractions/${id}`, { headers: await getHeaders() });
  return handleResponse<PDFExtraction>(res);
}

export async function listPDFExtractions(): Promise<PDFExtraction[]> {
  const res = await fetchWithAuth(`${API_BASE}/pdf/extractions`, { headers: await getHeaders() });
  return handleResponse<PDFExtraction[]>(res);
}

export async function deletePDFExtraction(id: string): Promise<void> {
  const res = await fetchWithAuth(`${API_BASE}/pdf/extractions/${id}`, { method: 'DELETE', headers: await getHeaders() });
  if (!res.ok && res.status !== 404) {
    const error: APIError = await res.json().catch(() => ({
      error: 'unknown', message: `HTTP ${res.status}: ${res.statusText}`, code: res.status,
    }));
    throw error;
  }
}

// ── Webhooks (MTA-18) ──

export async function createWebhook(url: string, events: string[]): Promise<Webhook> {
  const res = await fetchWithAuth(`${API_BASE}/webhooks`, {
    method: 'POST', headers: await getHeaders(), body: JSON.stringify({ url, events }),
  });
  return handleResponse<Webhook>(res);
}

export async function listWebhooks(): Promise<Webhook[]> {
  const res = await fetchWithAuth(`${API_BASE}/webhooks`, { headers: await getHeaders() });
  return handleResponse<Webhook[]>(res);
}

export async function updateWebhook(id: string, active: boolean): Promise<void> {
  const res = await fetchWithAuth(`${API_BASE}/webhooks/${id}`, {
    method: 'PATCH', headers: await getHeaders(), body: JSON.stringify({ active }),
  });
  await handleResponse(res);
}

export async function deleteWebhook(id: string): Promise<void> {
  const res = await fetchWithAuth(`${API_BASE}/webhooks/${id}`, { method: 'DELETE', headers: await getHeaders() });
  await handleResponse(res);
}

export async function listWebhookDeliveries(): Promise<WebhookDelivery[]> {
  const res = await fetchWithAuth(`${API_BASE}/webhooks/deliveries`, { headers: await getHeaders() });
  return handleResponse<WebhookDelivery[]>(res);
}

// ── Unified library ──

export async function listLibraryItems(params: {
  page?: number; per_page?: number; type?: string; status?: 'active' | 'pending' | 'processing' | 'completed' | 'failed'; search?: string; sort_dir?: 'asc' | 'desc'; favorite?: 'true'; archive?: 'all' | 'only'; tag?: string;
} = {}): Promise<PaginatedResponse<LibraryItem>> {
  const search = new URLSearchParams();
  Object.entries(params).forEach(([key, value]) => {
    if (value !== undefined && value !== '') search.set(key, String(value));
  });
  const res = await fetchWithAuth(`${API_BASE}/library/items?${search}`, { headers: await getHeaders() });
  return handleResponse<PaginatedResponse<LibraryItem>>(res);
}

export async function getLibraryPreferences(itemType: 'transcript' | 'audio' | 'pdf', itemId: string): Promise<LibraryPreferences> {
  const res = await fetchWithAuth(`${API_BASE}/library/items/${itemType}/${itemId}/preferences`, { headers: await getHeaders() });
  return handleResponse<LibraryPreferences>(res);
}

export async function updateLibraryPreferences(itemType: 'transcript' | 'audio' | 'pdf', itemId: string, updates: Partial<LibraryPreferences>): Promise<LibraryPreferences> {
  const res = await fetchWithAuth(`${API_BASE}/library/items/${itemType}/${itemId}/preferences`, {
    method: 'PATCH',
    headers: await getHeaders(),
    body: JSON.stringify(updates),
  });
  return handleResponse<LibraryPreferences>(res);
}

export async function getLibraryStats(): Promise<LibraryStats> {
  const res = await fetchWithAuth(`${API_BASE}/library/stats`, { headers: await getHeaders() });
  return handleResponse<LibraryStats>(res);
}

export async function getMediaSegments(
  itemType: 'transcript' | 'audio' | 'pdf',
  itemId: string,
): Promise<MediaSegment[]> {
  const res = await fetchWithAuth(`${API_BASE}/library/items/${itemType}/${itemId}/segments`, {
    headers: await getHeaders(),
  });
  return handleResponse<MediaSegment[]>(res);
}

// ── Collections ──

export interface Collection {
  id: string;
  name: string;
  description: string;
  user_id?: string;
  api_key_id?: string;
  item_count: number;
  /** A key from lib/collections.ts. Absent until the server assigns colors. */
  color?: string;
  created_at: string;
  updated_at: string;
}

export interface CollectionItem {
  id: string;
  collection_id: string;
  item_type: 'transcript' | 'audio' | 'pdf';
  item_id: string;
  item_title?: string;
  canonical_title?: string;
  item_status?: string;
  quality_warning?: string;
  omitted_ranges?: OmittedAudioRange[];
  coverage?: TranscriptCoverage;
  position: number;
  added_at: string;
}

export interface CollectionWithItems extends Collection {
  items: CollectionItem[];
}

export async function listCollections(): Promise<Collection[]> {
  const res = await fetchWithAuth(`${API_BASE}/collections`, { headers: await getHeaders() });
  return handleResponse<Collection[]>(res);
}

export async function createCollection(name: string, description?: string): Promise<Collection> {
  const res = await fetchWithAuth(`${API_BASE}/collections`, {
    method: 'POST', headers: await getHeaders(), body: JSON.stringify({ name, description: description || '' }),
  });
  return handleResponse<Collection>(res);
}

export async function getCollection(id: string): Promise<CollectionWithItems> {
  const res = await fetchWithAuth(`${API_BASE}/collections/${id}`, { headers: await getHeaders() });
  return handleResponse<CollectionWithItems>(res);
}

export async function updateCollection(id: string, data: { name?: string; description?: string }): Promise<Collection> {
  const res = await fetchWithAuth(`${API_BASE}/collections/${id}`, {
    method: 'PATCH', headers: await getHeaders(), body: JSON.stringify(data),
  });
  return handleResponse<Collection>(res);
}

export async function deleteCollection(id: string): Promise<void> {
  const res = await fetchWithAuth(`${API_BASE}/collections/${id}`, { method: 'DELETE', headers: await getHeaders() });
  if (!res.ok) throw new Error('Failed to delete collection');
}

export async function addCollectionItems(id: string, items: { item_type: string; item_id: string }[]): Promise<{ added: number }> {
  const res = await fetchWithAuth(`${API_BASE}/collections/${id}/items`, {
    method: 'POST', headers: await getHeaders(), body: JSON.stringify({ items }),
  });
  return handleResponse<{ added: number }>(res);
}

export async function removeCollectionItem(collectionId: string, itemId: string): Promise<void> {
  const res = await fetchWithAuth(`${API_BASE}/collections/${collectionId}/items/${itemId}`, { method: 'DELETE', headers: await getHeaders() });
  if (!res.ok) throw new Error('Failed to remove item from collection');
}

// ── Processing preferences ──

export interface ProcessingPreferences {
  /** New transcripts get a title and summary without anyone asking. */
  automatic_summaries: boolean;
}

export async function getProcessingPreferences(): Promise<ProcessingPreferences> {
  const res = await fetchWithAuth(`${API_BASE}/account/processing-preferences`, { headers: await getHeaders() });
  return handleResponse<ProcessingPreferences>(res);
}

export async function updateProcessingPreferences(preferences: ProcessingPreferences): Promise<ProcessingPreferences> {
  const res = await fetchWithAuth(`${API_BASE}/account/processing-preferences`, {
    method: 'PATCH',
    headers: await getHeaders(),
    body: JSON.stringify(preferences),
  });
  return handleResponse<ProcessingPreferences>(res);
}
