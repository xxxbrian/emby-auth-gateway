import { SvelteMap } from 'svelte/reactivity';
import { api, onSessionEnd } from './api/client.svelte';
import type { MediaItem } from './api/types';
import { router, setQuery } from './router.svelte';

// Catalogue metadata for list rows is fetched in batches (≤50 ids per source)
// for rows that are on screen, cached, and retried with backoff when the
// upstream catalogue is temporarily slow.

interface Entry {
  item: MediaItem;
  expires: number;
}

const AVAILABLE_TTL = 10 * 60_000;
const MISSING_TTL = 60_000;
const RETRY_TTL = 8_000;
const BATCH = 50;
const MAX_IN_FLIGHT = 2;

const cache = new SvelteMap<string, Entry>();
const queued = new Map<string, { id: string; source: string }>();
const inFlight = new Set<string>();
let running = 0;
let timer: ReturnType<typeof setTimeout> | undefined;
let generation = 0;

export const mediaKey = (id: string, source: string | null | undefined) => `${source || ''}:${id}`;

export function cachedMedia(id: string | null | undefined, source: string | null | undefined): MediaItem | undefined {
  if (!id) return undefined;
  return cache.get(mediaKey(id, source))?.item;
}

export function publishMedia(item: MediaItem, source: string) {
  const ttl = item.status === 'available' && !item.stale ? AVAILABLE_TTL : item.status === 'missing' ? MISSING_TTL : RETRY_TTL;
  cache.set(mediaKey(item.id, source), { item, expires: Date.now() + ttl });
  if (cache.size > 1500) {
    const oldest = cache.keys().next().value;
    if (oldest) cache.delete(oldest);
  }
}

/** Ensures metadata for an on-screen row is loaded or refreshed. */
export function requestMedia(id: string | null | undefined, source: string | null | undefined) {
  if (!id) return;
  if (!source) {
    if (!cache.has(mediaKey(id, ''))) publishMedia({ id, source_ref: '', status: 'source_changed' }, '');
    return;
  }
  const key = mediaKey(id, source);
  const entry = cache.get(key);
  if ((entry && entry.expires > Date.now()) || inFlight.has(key) || queued.has(key)) return;
  queued.set(key, { id, source });
  if (!timer) timer = setTimeout(flush, 30);
}

// On-screen rows register here; one shared sweep re-requests them so entries
// whose TTL lapsed (or that were served stale) refresh without a timer per row.
const SWEEP_MS = 10_000;
const watched = new Map<symbol, { id: string; source: string | null | undefined }>();
let sweep: ReturnType<typeof setInterval> | undefined;

/** Requests the item now and keeps it fresh until the returned stop is called. */
export function watchMedia(id: string, source: string | null | undefined): () => void {
  const token = Symbol();
  watched.set(token, { id, source });
  requestMedia(id, source);
  sweep ??= setInterval(() => {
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
  try {
    const res = await api<{ items: MediaItem[] }>('/media/items', { query: { ids: batch.map(([, v]) => v.id).join(','), source_ref: source } });
    if (gen !== generation) return;
    for (const [, v] of batch) {
      const item = res.items?.find((i) => i.id === v.id) ?? { id: v.id, source_ref: source, status: 'unavailable' as const };
      publishMedia(item, source);
    }
  } catch {
    if (gen !== generation) return;
    for (const [k, v] of batch) {
      const prev = cache.get(k)?.item;
      publishMedia(prev?.status === 'available' ? { ...prev, stale: true } : { id: v.id, source_ref: source, status: 'unavailable' }, source);
    }
  } finally {
    running--;
    batch.forEach(([k]) => inFlight.delete(k));
    if (queued.size && !timer) timer = setTimeout(flush, 30);
  }
}

onSessionEnd(() => {
  generation++;
  cache.clear();
  queued.clear();
  inFlight.clear();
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
