import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { chatDraft } from './chatDraft';

describe('chat drafts', () => {
  beforeEach(() => {
    const storage = new Map<string, string>();
    vi.stubGlobal('sessionStorage', {
      getItem: (key: string) => storage.get(key) ?? null,
      setItem: (key: string, value: string) => storage.set(key, value),
      removeItem: (key: string) => storage.delete(key),
    });
  });

  afterEach(() => vi.unstubAllGlobals());

  it('retains the original question on failure, including after reopening', async () => {
    const panel = chatDraft('me', 'audio', '1');
    panel.write('  Question A  ');
    await expect(panel.send(panel.read(), async () => { throw new Error('offline'); })).rejects.toThrow('offline');
    expect(chatDraft('me', 'audio', '1').read()).toBe('  Question A  ');
  });

  it('synchronizes edits and a successful send between mounted panels', async () => {
    const desktop = chatDraft('me', 'audio', '1');
    const sheet = chatDraft('me', 'audio', '1');
    const seen: string[] = [];
    const stop = desktop.subscribe(() => seen.push(desktop.read()));
    sheet.write('question');
    await sheet.send(sheet.read(), async () => 'answer');
    stop();
    sheet.write('another');
    expect(seen).toEqual(['question', '']);
    expect(desktop.read()).toBe('another');
  });

  it('keeps B if A completes after closing and reopening the sheet', async () => {
    const original = chatDraft('me', 'audio', '1');
    original.write('A');
    let finish!: () => void;
    const pending = original.send('A', () => new Promise<void>((resolve) => { finish = resolve; }));
    const reopened = chatDraft('me', 'audio', '1');
    reopened.write('B');
    finish();
    await pending;
    expect(reopened.read()).toBe('B');
    expect(chatDraft('me', 'audio', '1').read()).toBe('B');
  });

  it('isolates users, item types, individual items and anonymous panels', () => {
    const notify = vi.fn();
    const panel = chatDraft('me', 'audio', '1');
    const stop = panel.subscribe(notify);
    const others = [chatDraft('you', 'audio', '1'), chatDraft('me', 'pdf', '1'),
      chatDraft('me', 'audio', '2'), chatDraft(undefined, 'audio', '1')];
    for (const other of others) other.write('private');
    expect(notify).not.toHaveBeenCalled();
    expect(panel.read()).toBe('');
    expect(chatDraft(undefined, 'audio', '1').read()).toBe('');
    stop();
  });

  it('keeps edits synchronized if session storage is disabled', async () => {
    vi.stubGlobal('sessionStorage', undefined);
    const panel = chatDraft('me', 'audio', 'disabled');
    panel.write('A');
    const next = chatDraft('me', 'audio', 'disabled');
    expect(next.read()).toBe('A');
    await next.send('A', async () => 'done');
    expect(panel.read()).toBe('');
  });
});
