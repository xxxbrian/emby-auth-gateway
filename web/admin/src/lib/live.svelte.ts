import { checkSession, onSessionRefresh } from './api/client.svelte';
import type { LiveFrame } from './api/types';

export interface LivePoint {
  t: number;
  mbpsOut: number;
  mbpsIn: number;
  rps: number;
  playbacks: number;
}

const KEEP_POINTS = 150; // five minutes at the 2 s frame rate

type Status = 'idle' | 'connecting' | 'open' | 'reconnecting';

/** The single real-time feed (/live SSE) shared by every page. */
export const live = $state<{ frame: LiveFrame | null; points: LivePoint[]; status: Status; updatedAt: number; rates: Record<string, number> }>({
  frame: null,
  points: [],
  status: 'idle',
  updatedAt: 0,
  rates: {},
});

/** Stable identity of a live transfer across frames. */
export function transferKey(tr: { session_id: string; item_id: string; started_at: string }): string {
  return `${tr.session_id}|${tr.item_id}|${tr.started_at}`;
}

const lastBytes = new Map<string, { bytes: number; at: number }>();

function updateRates(frame: LiveFrame, now: number) {
  const rates: Record<string, number> = {};
  const seen = new Set<string>();
  for (const tr of frame.transfers ?? []) {
    const key = transferKey(tr);
    seen.add(key);
    const prev = lastBytes.get(key);
    if (prev && now > prev.at && tr.bytes_out >= prev.bytes) {
      const inst = ((tr.bytes_out - prev.bytes) * 8) / 1e6 / ((now - prev.at) / 1000);
      // Smooth bursty media delivery so the number is readable.
      rates[key] = live.rates[key] != null ? live.rates[key] * 0.6 + inst * 0.4 : inst;
    }
    lastBytes.set(key, { bytes: tr.bytes_out, at: now });
  }
  for (const key of lastBytes.keys()) if (!seen.has(key)) lastBytes.delete(key);
  live.rates = rates;
}

let source: EventSource | null = null;
let wanted = false;
let retry: ReturnType<typeof setTimeout> | undefined;
let attempts = 0;

function open() {
  if (source || !wanted || document.hidden) return;
  live.status = attempts ? 'reconnecting' : 'connecting';
  const es = new EventSource('/admin/api/v1/live', { withCredentials: true });
  source = es;
  es.onopen = () => {
    attempts = 0;
    live.status = 'open';
  };
  es.onmessage = (ev) => {
    try {
      const frame = JSON.parse(ev.data) as LiveFrame;
      live.frame = frame;
      live.updatedAt = Date.now();
      updateRates(frame, live.updatedAt);
      const tr = frame.overview?.traffic;
      const point: LivePoint = {
        t: Date.now() / 1000,
        mbpsOut: tr?.mbps_out ?? 0,
        mbpsIn: tr?.mbps_in ?? 0,
        rps: tr?.rps ?? 0,
        playbacks: frame.playbacks?.length ?? 0,
      };
      live.points = [...live.points.slice(-(KEEP_POINTS - 1)), point];
    } catch {
      // ignore malformed frame
    }
  };
  es.addEventListener('session', () => {
    // The server ended this stream for the session. If the session turns out
    // to be valid (e.g. it was refreshed meanwhile), reopen right away.
    close();
    void checkSession().then((state) => {
      if (state === 'valid') reopen();
      else if (state === 'unknown') backoff();
    });
  });
  es.onerror = () => {
    close();
    // A dead session closes the stream; confirm, but only a 401/403 ends it.
    // Network errors and 5xx/429 keep the session and back off.
    void checkSession();
    backoff();
  };
}

function backoff() {
  if (!wanted || retry) return;
  attempts++;
  live.status = 'reconnecting';
  retry = setTimeout(() => {
    retry = undefined;
    open();
  }, Math.min(30_000, 1000 * 2 ** Math.min(attempts, 5)));
}

/** Reconnects now, dropping any pending backoff. */
function reopen() {
  if (!wanted) return;
  close();
  attempts = 0;
  open();
}

// Reauth keeps the session but is a natural point to make sure the feed is up.
onSessionRefresh(() => {
  if (live.status !== 'open') reopen();
});

function close() {
  source?.close();
  source = null;
  if (retry) clearTimeout(retry);
  retry = undefined;
}

function onVisibility() {
  if (document.hidden) {
    close();
    live.status = 'idle';
  } else if (wanted) {
    attempts = 0;
    open();
  }
}

export function startLive() {
  if (wanted) return;
  wanted = true;
  document.addEventListener('visibilitychange', onVisibility);
  open();
}

export function stopLive() {
  wanted = false;
  document.removeEventListener('visibilitychange', onVisibility);
  close();
  live.frame = null;
  live.points = [];
  live.status = 'idle';
}
