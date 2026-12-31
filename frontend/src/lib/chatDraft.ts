import type { ChatItemType } from './api';

type Listener = () => void;
const listeners = new Map<string, Set<Listener>>();
const unsaved = new Map<string, string>();

// Session storage survives reopening a sheet. Its storage event doesn't fire
// in the same document, so notify the other mounted panel directly.
export function chatDraft(userId: string | undefined, itemType: ChatItemType, itemId: string) {
  const key = userId ? `media-tools:chat-draft:${userId}:${itemType}:${itemId}` : '';
  const local = new Set<Listener>();
  let anonymousText = '';

  function read() {
    if (!key) return anonymousText;
    const fallback = unsaved.get(key);
    if (fallback !== undefined) return fallback;
    try {
      return sessionStorage.getItem(key) ?? '';
    } catch {
      return '';
    }
  }

  function subscribe(listener: Listener) {
    const group = key ? listeners.get(key) ?? new Set<Listener>() : local;
    if (key) listeners.set(key, group);
    group.add(listener);
    return () => {
      group.delete(listener);
      if (key && !group.size) listeners.delete(key);
    };
  }

  function write(text: string) {
    if (key) {
      try {
        if (text) sessionStorage.setItem(key, text);
        else sessionStorage.removeItem(key);
        unsaved.delete(key);
      } catch {
        // Keep a usable, tab-local draft even with storage disabled.
        unsaved.set(key, text);
      }
    } else {
      anonymousText = text;
    }
    (key ? listeners.get(key) : local)?.forEach((notify) => notify());
  }

  async function send<T>(input: string, request: () => Promise<T>) {
    const response = await request();
    // The original sheet may have closed while the response was in flight.
    if (read() === input) write('');
    return response;
  }

  return { read, subscribe, write, send };
}
