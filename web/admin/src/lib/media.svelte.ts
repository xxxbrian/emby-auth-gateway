import { api, onSessionEnd } from './api/client.svelte';
import { queryClient } from './api/queries';
import type { MediaItem } from './api/types';
import { router, setQuery } from './router.svelte';

// Catalogue metadata for list rows is stored in the shared TanStack Query
// client under ['media', source, id] and populated via view-driven batched
// lookups (≤50 ids per source, bounded concurrency). No second backing cache.

const AVAILABLE_TTL = 10 * 60_000;
const MISSING_TTL = 60_000;
const RETRY_TTL = 8_000;
const MEDIA_GC_TIME = 15 * 60_000;
const MAX_MEDIA_ENTRIES = 1500;
const BATCH = 50;
const MAX_IN_FLIGHT = 2;
const SWEEP_MS = 10_000;

export const mediaQueryKey = (id: string, source: string | null | undefined) => ['media', source ?? '', id] as const;

function mediaStaleTime(item: MediaItem | undefined): number {
  if (!item) return 0;
  if (item.status === 'available' && !item.stale) return AVAILABLE_TTL;
  if (item.status === 'missing') return MISSING_TTL;
  return RETRY_TTL;
}

queryClient.setQueryDefaults(['media'], {
  gcTime: MEDIA_GC_TIME,
  staleTime: (query) => mediaStaleTime(query.state.data as MediaItem | undefined),
  refetchOnWindowFocus: false,
  refetchOnReconnect: false,
  placeholderData: undefined,
});

// Reactive revision bumped whenever any ['media', ...] entry changes in the
// shared QueryCache so lightweight $derived readers stay synchronized without
// copying entries into a parallel SvelteMap.
let cacheRevision = $state(0);
queryClient.getQueryCache().subscribe((event) => {
  if (event.query.queryKey[0] === 'media') cacheRevision++;
});

const queued = new Map<string, { id: string; source: string }>();
const inFlight = new Set<string>();
const batchControllers = new Set<AbortController>();
let running = 0;
let timer: ReturnType<typeof setTimeout> | undefined;
let generation = 0;

function mediaKey(id: string, source: string | null | undefined) {
  return `${source || ''}:${id}`;
}

function isWatchedKey(key: string): boolean {
  for (const w of watched.values()) {
    if (mediaKey(w.id, w.source) === key) return true;
  }
  return false;
}

export function cachedMedia(id: string | null | undefined, source: string | null | undefined): MediaItem | undefined {
  void cacheRevision;
  if (!id) return undefined;
  return queryClient.getQueryData<MediaItem>(mediaQueryKey(id, source));
}

/**
 * Merges a batch summary into any existing detail entry without dropping
 * detail-only fields (overview, media_streams, genres, etc.), while still
 * updating summary fields or status transitions.
 */
function mergeBatchItem(prev: MediaItem | undefined, next: MediaItem): MediaItem {
  if (!prev || prev.status !== 'available' || next.status !== 'available') return next;
  return { ...prev, ...next };
}

function pruneMediaCache() {
  const all = queryClient.getQueryCache().findAll({ queryKey: ['media'] });
  if (all.length <= MAX_MEDIA_ENTRIES) return;
  const active = new Set<string>();
  for (const w of watched.values()) active.add(mediaKey(w.id, w.source));
  const candidates = all
    .filter((q) => {
      if (q.getObserversCount() > 0 || q.state.fetchStatus !== 'idle') return false;
      const [, source, id] = q.queryKey as [string, string, string];
      return !active.has(mediaKey(id, source));
    })
    .sort((a, b) => a.state.dataUpdatedAt - b.state.dataUpdatedAt);
  let excess = all.length - MAX_MEDIA_ENTRIES;
  for (const q of candidates) {
    if (excess <= 0) break;
    queryClient.getQueryCache().remove(q);
    excess--;
  }
}

export function publishMedia(item: MediaItem, source: string, opts: { merge?: boolean } = {}) {
  queryClient.setQueryData<MediaItem>(mediaQueryKey(item.id, source), (prev) => (opts.merge ? mergeBatchItem(prev, item) : item));
  pruneMediaCache();
}

function isFresh(id: string, source: string): boolean {
  const key = mediaQueryKey(id, source);
  const state = queryClient.getQueryState<MediaItem>(key);
  if (!state?.data || state.isInvalidated) return false;
  return Date.now() - state.dataUpdatedAt < mediaStaleTime(state.data);
}

/** Ensures metadata for an on-screen row is loaded or refreshed. */
export function requestMedia(id: string | null | undefined, source: string | null | undefined) {
  if (!id) return;
  if (!source) {
    if (!queryClient.getQueryData<MediaItem>(mediaQueryKey(id, ''))) {
      publishMedia({ id, source_ref: '', status: 'source_changed' }, '');
    }
    return;
  }
  const key = mediaKey(id, source);
  if (isFresh(id, source) || inFlight.has(key) || queued.has(key)) return;
  queued.set(key, { id, source });
  if (!timer) timer = setTimeout(flush, 30);
}

// On-screen rows register here; one shared sweep re-requests them so entries
// whose TTL lapsed (or that were served stale) refresh without a timer per row.
const watched = new Map<symbol, { id: string; source: string | null | undefined }>();
let sweep: ReturnType<typeof setInterval> | undefined;

/** Requests the item now and keeps it fresh until the returned stop is called. */
export function watchMedia(id: string, source: string | null | undefined): () => void {
  const token = Symbol();
  watched.set(token, { id, source });
  requestMedia(id, source);
  sweep ??= setInterval(() => {
    if (document.hidden) return;
    for (const w of watched.values()) requestMedia(w.id, w.source);
  }, SWEEP_MS);
  return () => {
    watched.delete(token);
    if (!watched.size && sweep) {
      clearInterval(sweep);
      sweep = undefined;
    }
  };
}

function flush() {
  timer = undefined;
  for (const [k] of queued) {
    if (!isWatchedKey(k)) queued.delete(k);
  }
  while (running < MAX_IN_FLIGHT && queued.size) {
    const first = queued.values().next().value!;
    const batch = [...queued.entries()].filter(([, v]) => v.source === first.source).slice(0, BATCH);
    batch.forEach(([k]) => {
      queued.delete(k);
      inFlight.add(k);
    });
    void load(first.source, batch);
  }
}

async function load(source: string, batch: [string, { id: string }][]) {
  running++;
  const gen = generation;
  const controller = new AbortController();
  batchControllers.add(controller);
  try {
    const res = await api<{ items: MediaItem[] }>('/media/items', {
      query: { ids: batch.map(([, v]) => v.id).join(','), source_ref: source },
      signal: controller.signal,
    });
    if (gen !== generation) return;
    for (const [, v] of batch) {
      const item = res.items?.find((i) => i.id === v.id) ?? { id: v.id, source_ref: source, status: 'unavailable' as const };
      publishMedia(item, source, { merge: true });
    }
  } catch {
    if (gen !== generation) return;
    for (const [, v] of batch) {
      const prev = queryClient.getQueryData<MediaItem>(mediaQueryKey(v.id, source));
      publishMedia(prev?.status === 'available' ? { ...prev, stale: true } : { id: v.id, source_ref: source, status: 'unavailable' }, source, { merge: false });
    }
  } finally {
    batchControllers.delete(controller);
    running--;
    batch.forEach(([k]) => inFlight.delete(k));
    if (gen === generation && queued.size && !timer) timer = setTimeout(flush, 30);
  }
}

onSessionEnd(() => {
  generation++;
  if (timer) {
    clearTimeout(timer);
    timer = undefined;
  }
  if (sweep) {
    clearInterval(sweep);
    sweep = undefined;
  }
  watched.clear();
  queued.clear();
  inFlight.clear();
  for (const c of batchControllers) c.abort();
  batchControllers.clear();
  cacheRevision++;
});

/** Media detail sheet state lives in the URL so links and reloads keep it. */
export interface MediaRef {
  id: string;
  source: string | null;
  user?: string | null;
}

export function openMedia(ref: MediaRef) {
  setQuery({ media: ref.id, media_source: ref.source || null, media_user: ref.user || null }, { replace: false });
}

export function closeMedia() {
  setQuery({ media: null, media_source: null, media_user: null, media_at: null });
}

export function selectedMedia(): MediaRef | null {
  const q = router.route.query;
  const id = q.get('media');
  return id ? { id, source: q.get('media_source'), user: q.get('media_user') } : null;
}

/** Svelte action reporting whether the element is near the viewport. */
export function visibility(node: HTMLElement, onChange: (visible: boolean) => void) {
  let cb = onChange;
  if (typeof IntersectionObserver === 'undefined') {
    cb(true);
    return { update: (next: (visible: boolean) => void) => (cb = next), destroy() {} };
  }
  const observer = new IntersectionObserver((entries) => cb(entries.some((e) => e.isIntersecting)), { rootMargin: '200px' });
  observer.observe(node);
  return {
    update(next: (visible: boolean) => void) {
      cb = next;
    },
    destroy() {
      observer.disconnect();
    },
  };
}
