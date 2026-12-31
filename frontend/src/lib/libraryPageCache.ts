import type { LibraryItem } from './api';

export type LibraryPageData = {
  rows: LibraryItem[];
  total: number;
  totalPages: number;
};

const MAX_CACHED_PAGES = 12;

// The last few pages, so Back renders the list at once and scroll restoration
// has something to land on. Each visit still refreshes in the background.
const pageCache = new Map<string, LibraryPageData>();

export function getCachedLibraryPage(key: string): LibraryPageData | null {
  return pageCache.get(key) ?? null;
}

export function hasCachedLibraryPage(key: string): boolean {
  return pageCache.has(key);
}

export function setCachedLibraryPage(key: string, page: LibraryPageData): void {
  pageCache.set(key, page);
  if (pageCache.size > MAX_CACHED_PAGES) {
    const oldest = pageCache.keys().next().value;
    if (oldest !== undefined) pageCache.delete(oldest);
  }
}

export function clearLibraryPageCache(): void {
  pageCache.clear();
}
