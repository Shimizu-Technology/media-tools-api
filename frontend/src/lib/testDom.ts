import { act, type ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import { vi } from 'vitest';

// jsdom provides real DOM events but has no media decoder or layout engine.
// Tests explicitly deliver metadata, playback and network failures.
export function createTestDom() {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  const load = vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => {});
  const play = vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
  const scroll = HTMLElement.prototype.scrollIntoView;
  HTMLElement.prototype.scrollIntoView = vi.fn();
  let mounted = true;
  async function unmount() {
    if (mounted) await act(async () => root.unmount());
    mounted = false;
  }
  return {
    container, load, play, unmount,
    render: async (node: ReactNode) => act(async () => root.render(node)),
    async cleanup() {
      await unmount();
      container.remove();
      HTMLElement.prototype.scrollIntoView = scroll;
      vi.restoreAllMocks();
      vi.unstubAllGlobals();
    },
  };
}

export type TestDomHandle = ReturnType<typeof createTestDom>;
