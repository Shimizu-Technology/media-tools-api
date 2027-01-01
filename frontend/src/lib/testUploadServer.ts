import { vi } from 'vitest';

type Reply = { status: number; body: unknown } | 'network-error' | 'cut-off';
/** `network-error` fails before anything is sent, `reply-lost` after the whole file is, and `silent` never answers. */
type StorageResult = number | 'network-error' | 'reply-lost' | 'silent';
type Call = { path: string; body: unknown };

const json = (status: number, body: unknown): Reply => ({ status, body });

/**
 * Stands in for the API and for storage by replacing `fetch` and
 * `XMLHttpRequest`, so a test runs the real client code without a network.
 * Queue replies per step; once a queue is empty the step succeeds.
 */
export function installUploadServer() {
  const calls: Call[] = [];
  const queues = { presign: [] as Reply[], complete: [] as Reply[], transcribe: [] as Reply[], storage: [] as StorageResult[] };
  let issued = 0;

  const answer = (path: string): Reply => {
    if (path.endsWith('/audio/uploads/presign')) {
      const queued = queues.presign.shift();
      if (queued) return queued;
      issued += 1;
      return json(200, { upload_url: `https://storage.test/${issued}`, object_key: `audio/${issued}.webm`, stored_name: `${issued}.webm`, upload_id: 'u', expires_in: '360m' });
    }
    if (path.endsWith('/audio/uploads/complete')) return queues.complete.shift() ?? json(202, { id: 'item-1', status: 'pending' });
    if (path.endsWith('/audio/transcribe')) return queues.transcribe.shift() ?? json(202, { id: 'item-from-api', status: 'pending' });
    return json(200, { data: [] });
  };

  vi.stubGlobal('fetch', vi.fn(async (input: string, init?: RequestInit) => {
    calls.push({ path: input, body: typeof init?.body === 'string' ? JSON.parse(init.body) : init?.body });
    const reply = answer(input);
    if (reply === 'network-error') throw new TypeError('Failed to fetch');
    if (reply === 'cut-off') return new Response('{"id":"item-', { status: 202 });
    return new Response(JSON.stringify(reply.body), { status: reply.status, headers: { 'Content-Type': 'application/json' } });
  }));

  vi.stubGlobal('XMLHttpRequest', class {
    upload: { onprogress?: (event: unknown) => void } = {};
    status = 0;
    onload?: () => void;
    onerror?: () => void;
    onabort?: () => void;
    private url = '';
    open(_method: string, url: string) { this.url = url; }
    setRequestHeader() { /* Not checked here. */ }
    // Real browsers fire the event before abort() returns.
    abort() { this.onabort?.(); }
    send(file: File) {
      calls.push({ path: this.url, body: file });
      const result = queues.storage.shift() ?? 200;
      if (result === 'silent') return;
      queueMicrotask(() => {
        if (result !== 'network-error') this.upload.onprogress?.({ lengthComputable: true, loaded: file.size, total: file.size });
        if (typeof result === 'string') return this.onerror?.();
        this.status = result;
        this.onload?.();
      });
    }
  });

  return {
    queues,
    json,
    /** Calls whose path contains `part`, for example 'complete' or 'storage.test'. */
    callsTo: (part: string) => calls.filter((call) => call.path.includes(part)),
  };
}
