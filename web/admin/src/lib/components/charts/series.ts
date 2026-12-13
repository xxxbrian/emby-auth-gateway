import type { MetricsResult } from '../../api/types';
import type { ChartSeries } from './TimeChart.svelte';
import type { MessageKey } from '../../i18n/index.svelte';
import { t } from '../../i18n/index.svelte';

/** Picks named series from a metrics response in a fixed color order. */
export function pick(m: MetricsResult | undefined, defs: { key: string; label: MessageKey; color: string; kind?: ChartSeries['kind']; scale?: number }[]): ChartSeries[] {
  if (!m) return [];
  return defs.map((d) => ({
    key: d.key,
    label: t(d.label),
    color: d.color,
    kind: d.kind,
    values: (m.series[d.key] ?? []).map((v) => (v == null ? null : d.scale ? v * d.scale : v)),
  }));
}

/** Restart markers inside the chart (the first boot at the range start is the
 * baseline and implied). Hour-row boots are approximate: mark them as such. */
export function bootMarkers(m: MetricsResult | undefined): { t: number; label: string }[] {
  if (!m || m.boots.length < 2) return [];
  return m.boots.slice(1).map((b) => ({ t: b.t, label: t(b.resolution === '1h' ? 'chart.restart_hour' : 'chart.restart') }));
}
