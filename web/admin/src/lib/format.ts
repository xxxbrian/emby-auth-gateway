import { intlLocale, t } from './i18n/index.svelte';

const TICKS_PER_SECOND = 10_000_000;

export function num(n: number | null | undefined, digits = 0): string {
  if (n == null || !Number.isFinite(n)) return '—';
  return new Intl.NumberFormat(intlLocale(), { maximumFractionDigits: digits, minimumFractionDigits: 0 }).format(n);
}

export function compact(n: number | null | undefined): string {
  if (n == null || !Number.isFinite(n)) return '—';
  return new Intl.NumberFormat(intlLocale(), { notation: 'compact', maximumFractionDigits: 1 }).format(n);
}

export function pct(ratio: number | null | undefined, digits = 1): string {
  if (ratio == null || !Number.isFinite(ratio)) return '—';
  const v = ratio * 100;
  return `${v < 10 && v > 0 ? v.toFixed(digits) : Math.round(v * 10) / 10}%`;
}

const BYTE_UNITS = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];

/** Binary sizes with conventional short units (1 KB = 1024 B). */
export function bytes(n: number | null | undefined, digits = 1): string {
  if (n == null || !Number.isFinite(n)) return '—';
  let v = Math.abs(n);
  let i = 0;
  while (v >= 1024 && i < BYTE_UNITS.length - 1) {
    v /= 1024;
    i++;
  }
  const text = i === 0 ? String(Math.round(v)) : v >= 100 ? v.toFixed(0) : v.toFixed(digits);
  return `${n < 0 ? '-' : ''}${text} ${BYTE_UNITS[i]}`;
}

/** Megabits per second, scaled to Kbps/Gbps when clearer. */
export function mbps(n: number | null | undefined): string {
  if (n == null || !Number.isFinite(n)) return '—';
  if (n >= 1000) return `${(n / 1000).toFixed(2)} Gbps`;
  if (n >= 10) return `${n.toFixed(0)} Mbps`;
  if (n >= 1) return `${n.toFixed(1)} Mbps`;
  if (n > 0) {
    const k = n * 1000;
    return `${k < 10 ? k.toFixed(1) : k.toFixed(0)} Kbps`;
  }
  return '0 Mbps';
}

export function ms(n: number | null | undefined): string {
  if (n == null || !Number.isFinite(n)) return '—';
  if (n >= 10_000) return `${(n / 1000).toFixed(0)} s`;
  if (n >= 1000) return `${(n / 1000).toFixed(1)} s`;
  return `${Math.round(n)} ms`;
}

/** Human duration such as "1h 05m" or "3m 20s". */
export function duration(seconds: number | null | undefined): string {
  if (seconds == null || !Number.isFinite(seconds)) return '—';
  const s = Math.max(0, Math.round(seconds));
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  const u = { d: t('unit.d'), h: t('unit.h'), m: t('unit.m'), s: t('unit.s') };
  if (d > 0) return `${d}${u.d} ${h}${u.h}`;
  if (h > 0) return `${h}${u.h} ${String(m).padStart(2, '0')}${u.m}`;
  if (m > 0) return `${m}${u.m} ${String(sec).padStart(2, '0')}${u.s}`;
  return `${sec}${u.s}`;
}

/** Media clock for ticks, e.g. 1:02:03 or 12:04. */
export function clock(ticks: number | null | undefined): string {
  if (ticks == null || !Number.isFinite(ticks)) return '—';
  const s = Math.max(0, Math.floor(ticks / TICKS_PER_SECOND));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  return h > 0 ? `${h}:${String(m).padStart(2, '0')}:${String(sec).padStart(2, '0')}` : `${m}:${String(sec).padStart(2, '0')}`;
}

export function ticksToSeconds(ticks: number): number {
  return ticks / TICKS_PER_SECOND;
}

export function toDate(v: string | number | Date | null | undefined): Date | null {
  if (v == null || v === '') return null;
  const d = v instanceof Date ? v : new Date(typeof v === 'number' ? v : v);
  return Number.isNaN(d.getTime()) || d.getFullYear() < 1970 ? null : d;
}

export function dateTime(v: string | number | Date | null | undefined, withSeconds = false): string {
  const d = toDate(v);
  if (!d) return '—';
  const sameYear = d.getFullYear() === new Date().getFullYear();
  return new Intl.DateTimeFormat(intlLocale(), {
    year: sameYear ? undefined : 'numeric',
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: withSeconds ? '2-digit' : undefined,
    hour12: false,
  }).format(d);
}

export function time(v: string | number | Date | null | undefined, withSeconds = false): string {
  const d = toDate(v);
  if (!d) return '—';
  return new Intl.DateTimeFormat(intlLocale(), { hour: '2-digit', minute: '2-digit', second: withSeconds ? '2-digit' : undefined, hour12: false }).format(d);
}

export function relative(v: string | number | Date | null | undefined, now = Date.now()): string {
  const d = toDate(v);
  if (!d) return '—';
  const diff = (d.getTime() - now) / 1000;
  const abs = Math.abs(diff);
  const rtf = new Intl.RelativeTimeFormat(intlLocale(), { numeric: 'auto' });
  if (abs < 10) return t('time.just_now');
  if (abs < 60) return rtf.format(Math.round(diff), 'second');
  if (abs < 3600) return rtf.format(Math.round(diff / 60), 'minute');
  if (abs < 86400) return rtf.format(Math.round(diff / 3600), 'hour');
  if (abs < 86400 * 30) return rtf.format(Math.round(diff / 86400), 'day');
  return dateTime(d);
}

/** Season/episode label like S01E05. */
export function episode(season?: number | null, ep?: number | null): string {
  const s = season != null && season > 0 ? `S${String(season).padStart(2, '0')}` : '';
  const e = ep != null && ep > 0 ? `E${String(ep).padStart(2, '0')}` : '';
  return s + e;
}

export function humanize(code: string | null | undefined): string {
  if (!code) return '';
  return code.replace(/[_-]+/g, ' ').replace(/^\w/, (c) => c.toUpperCase());
}

/** Width of one chart bucket, e.g. "5 min", "1 h", "1 d". */
export function stepLabel(seconds: number): string {
  if (seconds % 86400 === 0) return t('step.days', { n: seconds / 86400 });
  if (seconds % 3600 === 0) return t('step.hours', { n: seconds / 3600 });
  return t('step.minutes', { n: Math.round(seconds / 60) });
}
