import { router, setQuery } from './router.svelte';

/** Preset ranges, newest first in the picker. */
export const PRESETS = ['1h', '6h', '24h', '7d', '30d', '90d', '1y'] as const;
export type Preset = (typeof PRESETS)[number];

const PRESET_SECONDS: Record<Preset, number> = {
  '1h': 3600,
  '6h': 6 * 3600,
  '24h': 86400,
  '7d': 7 * 86400,
  '30d': 30 * 86400,
  '90d': 90 * 86400,
  '1y': 365 * 86400,
};

interface TimeRange {
  preset: Preset | null;
  from: Date;
  to: Date;
}

const DEFAULT_PRESET: Preset = '24h';

/** The shared range follows the user across pages and lives in the URL. */
const shared = $state<{ preset: Preset | null; from: string | null; to: string | null }>({ preset: DEFAULT_PRESET, from: null, to: null });

function isPreset(v: string | null): v is Preset {
  return !!v && (PRESETS as readonly string[]).includes(v);
}

/** Parses a URL date parameter; null when missing or not a date. */
export function validDate(v: string | null): Date | null {
  if (!v) return null;
  const d = new Date(v);
  return Number.isNaN(d.getTime()) ? null : d;
}

/** Reads the range from the URL, falling back to (and writing) the shared one. */
export function syncRangeFromURL() {
  const q = router.route.query;
  const preset = q.get('range');
  const from = validDate(q.get('from'));
  const to = validDate(q.get('to'));
  if (from && to && from < to) {
    shared.preset = null;
    shared.from = from.toISOString();
    shared.to = to.toISOString();
    return;
  }
  if (isPreset(preset)) {
    shared.preset = preset;
    shared.from = shared.to = null;
    return;
  }
  setQuery(rangeQuery());
}

function rangeQuery(): Record<string, string | null> {
  return shared.preset ? { range: shared.preset, from: null, to: null } : { range: null, from: shared.from, to: shared.to };
}

export function setPreset(preset: Preset) {
  shared.preset = preset;
  shared.from = shared.to = null;
  setQuery(rangeQuery());
}

export function setAbsolute(from: Date, to: Date) {
  if (!(from < to)) return;
  shared.preset = null;
  shared.from = from.toISOString();
  shared.to = to.toISOString();
  setQuery(rangeQuery());
}

/** Resolves the current range; presets are anchored at "now" when read. */
export function currentRange(now = Date.now()): TimeRange {
  if (shared.preset) {
    return { preset: shared.preset, from: new Date(now - PRESET_SECONDS[shared.preset] * 1000), to: new Date(now) };
  }
  return { preset: null, from: new Date(shared.from!), to: new Date(shared.to!) };
}

export function rangeState() {
  return shared;
}

/** Wall clock that advances every 30 s so preset ranges roll forward. */
export const clockState = $state<{ now: number }>({ now: Date.now() });
setInterval(() => (clockState.now = Date.now()), 30_000);

/**
 * The current range with presets anchored to the shared clock, floored to
 * stepMs. Reactive: the result changes when the selection or the bucket
 * changes, so query keys built from it roll forward without refetchInterval.
 */
export function rollingRange(stepMs = 30_000): TimeRange {
  return currentRange(Math.floor(clockState.now / stepMs) * stepMs);
}
