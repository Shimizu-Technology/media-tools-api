// @vitest-environment jsdom
import { act, createElement, type ComponentType } from 'react';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { PendingRecording } from '../lib/recordingStore';
import { createTestDom, type TestDomHandle } from '../lib/testDom';
import { installUploadServer } from '../lib/testUploadServer';
import { CapturePage } from './CapturePage';
import { HomePage } from './HomePage';

const recording: PendingRecording = { id: 'draft-1', blob: new Blob(['audio'], { type: 'audio/webm' }), mimeType: 'audio/webm', durationSeconds: 5, createdAt: 1_790_000_000_000 };

vi.mock('../lib/recordingStore', () => ({
  deleteRecordingDraft: async () => undefined,
  listRecordingDrafts: async () => [recording],
  recoverInterruptedRecordings: async () => 0,
}));
vi.mock('../contexts/useAIProcessingConsent', () => ({ useAIProcessingConsent: () => ({ requestConsent: async () => true }) }));
vi.mock('../contexts/useLibraryActivity', () => ({ useLibraryActivity: () => ({ activeItems: [] }) }));
vi.mock('../components/ProcessingLink', () => ({ ProcessingLink: () => null }));

describe('trying a failed upload again', () => {
  let dom: TestDomHandle;
  let server: ReturnType<typeof installUploadServer>;

  beforeEach(() => {
    localStorage.clear();
    dom = createTestDom();
    server = installUploadServer();
    // jsdom cannot make blob links, which the recording's player needs.
    vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: () => 'blob:test', revokeObjectURL: () => undefined }));
  });

  afterEach(async () => { await dom.cleanup(); });

  const open = async (page: ComponentType) => {
    const router = createMemoryRouter([{ path: '/', element: createElement(page) }, { path: '*', element: createElement('p', null, 'item page') }]);
    await dom.render(createElement(RouterProvider, { router }));
  };
  const button = (label: string) => Array.from(dom.container.querySelectorAll('button')).find((node) => node.textContent?.trim() === label);
  const alert = () => dom.container.querySelector('[role="alert"]')?.textContent ?? '';
  // React shows an update when act ends, so each look at the page gets its own.
  const until = (check: () => void) => vi.waitFor(async () => {
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    check();
  });

  async function expectRetryToFinish() {
    expect(server.callsTo('/audio/transcribe')).toHaveLength(0);
    await act(async () => button('Try again')!.click());
    await until(() => expect(dom.container.textContent).toContain('item page'));
    expect(server.callsTo('storage.test')).toHaveLength(2);
  }

  it('keeps a chosen file on the Add page', async () => {
    server.queues.storage.push('network-error');
    await open(CapturePage);
    const input = dom.container.querySelector<HTMLInputElement>('input[type="file"]')!;
    Object.defineProperty(input, 'files', { value: [new File(['audio'], 'lecture.m4a', { type: 'audio/mp4' })] });
    await act(async () => { input.dispatchEvent(new Event('change', { bubbles: true })); });
    await until(() => expect(alert()).toContain('You do not need to choose lecture.m4a again'));
    await expectRetryToFinish();
  });

  it('keeps a recording on the Add page', async () => {
    server.queues.storage.push('network-error');
    await open(CapturePage);
    await act(async () => button('Upload')!.click());
    await until(() => expect(alert()).toContain('The recording is still saved on this device.'));
    await expectRetryToFinish();
  });

  it('keeps a recording on Home', async () => {
    server.queues.storage.push('network-error');
    await open(HomePage);
    await act(async () => button('Transcribe')!.click());
    await until(() => expect(alert()).toContain('The recording is still saved on this device.'));
    await expectRetryToFinish();
  });
});
