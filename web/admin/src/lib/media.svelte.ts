import { api, auth, onSessionEnd } from './api/client.svelte';
import { queryClient } from './api/queries';
import type { MediaItem } from './api/types';
import { router, setQuery } from './router.svelte';

// Catalogue metadata lives in the shared TanStack Query client under
// ['media', source, id], populated by view-driven batched lookups.

const AVAILABLE_TTL = 10 * 60_000;
const MISSING_TTL = 60_000;
const RETRY_TTL = 8_000;
const MEDIA_GC_TIME = 15 * 60_000;
const MAX_MEDIA_ENTRIES = 1500;
const BATCH = 50;
const MAX_IN_FLIGHT = 2;
const SWEEP_MS = 10_000;

export const mediaQueryKey = (id: string, source: string | null | undefined) => ['media', source ?? '', id] as const;

// Detail answers are tracked separately from the shared entry: batch summary
// writes renew its dataUpdatedAt, so detail freshness and the retry budget
// may not read it. attempts counts consecutive outcomes needing a retry.
const detailTrack = new Map<string, { fetchedAt: number; attempts: number }>();
const DETAIL_RETRY_LIMIT = 8;
const DETAIL_RETRY_DELAY = 4000;

function trackKey(parts: readonly unknown[]): string {
  return `${(parts[1] as string) || ''}:${parts[2] as string}`;
}

export function recordDetailOutcome(keyParts: readonly unknown[], outcome: 'usable' | 'retry' | 'failed' | 'restart') {
  const key = trackKey(keyParts);
  const prev = mediaDetailState(keyParts);
  let attempts = 0;
  if (outcome === 'retry') attempts = prev.attempts + 1;
  if (outcome === 'failed') attempts = DETAIL_RETRY_LIMIT;
  detailTrack.set(key, { fetchedAt: outcome === 'usable' ? Date.now() : prev.fetchedAt, attempts });
}

/** Independent detail freshness and retry state for one shared media key. */
export function mediaDetailState(keyParts: readonly unknown[]): { fetchedAt: number; attempts: number } {
  return detailTrack.get(trackKey(keyParts)) ?? { fetchedAt: 0, attempts: 0 };
}

export function mediaDetailRetryDelay(keyParts: readonly unknown[]): number | false {
  const { attempts } = mediaDetailState(keyParts);
  return attempts > 0 && attempts < DETAIL_RETRY_LIMIT ? DETAIL_RETRY_DELAY : false;
}

export function mediaDetailRetriesSpent(keyParts: readonly unknown[]): boolean {
  return mediaDetailState(keyParts).attempts >= DETAIL_RETRY_LIMIT;
}

function mediaStaleTime(item: MediaItem | undefined): number {
  if (!item) return 0;
  if (item.status === 'available' && !item.stale) return AVAILABLE_TTL;
  if (item.status === 'missing') return MISSING_TTL;
  return RETRY_TTL;
}

// Rows read entries through getQueryData, so the core treats them as
// unobserved; pruning below owns retention: watched entries are never
// evicted, idle unwatched entries age out MEDIA_GC_TIME after the last write.
queryClient.setQueryDefaults(['media'], {
  gcTime: Infinity,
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
  if (event.query.queryKey[0] !== 'media') return;
  // A later batch can clear the shared query's HTTP error, but it cannot
  // answer the detail request. Keep manual retry available until it succeeds.
  if (event.type === 'updated' && event.action.type === 'error' && event.query.state.status === 'error') {
    recordDetailOutcome(event.query.queryKey, 'failed');
  }
  cacheRevision++;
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

// Shared write rules: `missing` and `source_changed` are authoritative; a transient `unavailable`
// keeps the last usable entry flagged `stale`. Recovery merges batch summary fields over detail-only
// fields (the batch omits overview, media_streams, genres, container, rating) and clears the stale
// flag once the server stops sending it.
export function mergeMediaItem(prev: MediaItem | undefined, next: MediaItem): MediaItem {
  if (next.status === 'available' && prev?.status === 'available') {
    const merged = { ...prev, ...next };
    if (next.stale !== true) delete merged.stale;
    return merged;
  }
  if (next.status === 'unavailable') {
    if (prev?.status === 'available') return { ...prev, stale: true };
    if (prev?.status === 'missing' || prev?.status === 'source_changed') return prev;
  }
  return next;
}

function pruneMediaCache() {
  const all = queryClient.getQueryCache().findAll({ queryKey: ['media'] });
  const active = new Set<string>();
  for (const w of watched.values()) active.add(mediaKey(w.id, w.source));
  const idle = (q: (typeof all)[number]) => {
    if (q.getObserversCount() > 0 || q.state.fetchStatus !== 'idle') return false;
    const [, source, id] = q.queryKey as [string, string, string];
    return !active.has(mediaKey(id, source));
  };
  const drop = (q: (typeof all)[number]) => {
    queryClient.getQueryCache().remove(q);
    detailTrack.delete(trackKey(q.queryKey));
  };
  // Idle, unwatched entries age out MEDIA_GC_TIME after their last write.
  const now = Date.now();
  for (const q of all) if (idle(q) && now - q.state.dataUpdatedAt >= MEDIA_GC_TIME) drop(q);
  const remaining = queryClient.getQueryCache().findAll({ queryKey: ['media'] });
  const excess = remaining.length - MAX_MEDIA_ENTRIES;
  if (excess <= 0) return;
  const oldest = remaining.filter(idle).sort((a, b) => a.state.dataUpdatedAt - b.state.dataUpdatedAt);
  oldest.slice(0, excess).forEach(drop);
}

export function publishMedia(item: MediaItem, source: string, opts: { merge?: boolean } = {}) {
  queryClient.setQueryData<MediaItem>(mediaQueryKey(item.id, source), (prev) => (opts.merge ? mergeMediaItem(prev, item) : item));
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
  // Session-owned: nothing is fetched while signed out. Rows stay registered
  // in `watched`, so the sweep re-requests once a session is active again.
  if (auth.value.status !== 'authenticated') return;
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
    pruneMediaCache();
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
  for (const [k] of queued) if (!isWatchedKey(k)) queued.delete(k);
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
    // A failed batch is the same transient outcome as `unavailable`: usable rows keep their fields, empty rows become retryable.
    if (gen !== generation) return;
    for (const [, v] of batch) publishMedia({ id: v.id, source_ref: source, status: 'unavailable' }, source, { merge: true });
  } finally {
    batchControllers.delete(controller);
    running--;
    // Only the owning generation may release its keys — after a session retirement the same ids may already be in flight for the new session.
    if (gen === generation) {
      batch.forEach(([k]) => inFlight.delete(k));
      if (queued.size && !timer) timer = setTimeout(flush, 30);
    }
  }
}

onSessionEnd(() => {
  generation++;
  if (timer) clearTimeout(timer);
  timer = undefined;
  queued.clear();
  inFlight.clear();
  detailTrack.clear();
  for (const c of batchControllers) c.abort();
  batchControllers.clear();
  cacheRevision++;
  // `watched` and its sweep survive: the rows are still on screen and the sweep re-requests them once a session is active again.
  for (const w of watched.values()) requestMedia(w.id, w.source);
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
  if (typeof IntersectionObserver === 'undefined') {
    onChange(true);
    return {};
  }
  let cb = onChange;
  const observer = new IntersectionObserver((entries) => cb(entries.some((e) => e.isIntersecting)), { rootMargin: '200px' });
  observer.observe(node);
  return { update: (next: (visible: boolean) => void) => (cb = next), destroy: () => observer.disconnect() };
}
