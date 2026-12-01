import type { Waits } from '../../api/types';

// A wait only matters once one continuous interval passes its threshold
// (ADR 0003). Totals include ordinary reads and writes, so they are not used.
const THRESHOLDS: Record<string, number> = {
  upstream_stall: 10_000,
  consumer_starvation: 2_000,
  pool_contention: 2_000,
  downstream_stall: 10_000,
  close_join_stall: 10_000,
};

export type StallKind = 'upstream' | 'starved' | 'memory' | 'client' | 'closing';

/** Stalls that crossed their threshold, longest single interval each. */
export function stalls(w: Waits | null | undefined): { kind: StallKind; ms: number }[] {
  const out: { kind: StallKind; ms: number }[] = [];
  const max = (k: keyof Waits) => w?.[k]?.max ?? 0;
  const over = (k: keyof Waits) => max(k) >= THRESHOLDS[k];
  if (over('upstream_stall')) out.push({ kind: 'upstream', ms: max('upstream_stall') });
  if (over('consumer_starvation')) out.push({ kind: 'starved', ms: max('consumer_starvation') });
  if (over('pool_contention')) out.push({ kind: 'memory', ms: max('pool_contention') });
  if (over('downstream_stall')) out.push({ kind: 'client', ms: max('downstream_stall') });
  if (over('close_join_stall')) out.push({ kind: 'closing', ms: max('close_join_stall') });
  return out;
}

export function isThresholdWait(condition: string, durationMS: number): boolean {
  return condition in THRESHOLDS && durationMS >= THRESHOLDS[condition];
}

/** Client-side endings (seek, stop, network drop) are not gateway failures. */
export function outcomeTone(outcome: string, invariant: boolean): 'good' | 'neutral' | 'critical' {
  if (invariant) return 'critical';
  if (outcome === 'success') return 'good';
  if (outcome === 'canceled' || outcome === 'downstream_error') return 'neutral';
  return 'critical';
}
