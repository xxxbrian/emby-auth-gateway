<script lang="ts">
  // Chart with its title, a legend that names every series (line key + a
  // summary value, so identity never rests on color alone), and stable
  // loading/error handling that keeps the previous frame while refetching.
  import type { Snippet } from 'svelte';
  import TimeChart, { type ChartSeries } from './TimeChart.svelte';
  import ErrorState from '../ui/ErrorState.svelte';
  import { t } from '../../i18n/index.svelte';

  let {
    title,
    t: times = [],
    series = [],
    format,
    summary = 'peak',
    yMax,
    height = 180,
    stepSeconds,
    markers = [],
    onzoom,
    loading = false,
    error = null,
    onretry,
    headline,
    integer = false,
  }: {
    title: string;
    t?: number[];
    series?: ChartSeries[];
    format: (v: number) => string;
    summary?: 'peak' | 'avg' | 'last';
    yMax?: number;
    height?: number;
    stepSeconds?: number;
    markers?: { t: number; label: string }[];
    onzoom?: (from: Date, to: Date) => void;
    loading?: boolean;
    error?: unknown;
    onretry?: () => void;
    headline?: Snippet;
    integer?: boolean;
  } = $props();

  function summarize(values: (number | null)[]): number | null {
    const v = values.filter((x): x is number => x != null);
    if (!v.length) return null;
    if (summary === 'avg') return v.reduce((a, b) => a + b, 0) / v.length;
    if (summary === 'last') return v[v.length - 1];
    return Math.max(...v);
  }
  const summaryLabel = $derived(summary === 'avg' ? t('chart.avg') : summary === 'last' ? t('chart.latest') : t('chart.peak'));
</script>

<section class="card min-w-0 px-4 pt-3 pb-2" aria-label={title}>
  <header class="mb-2 flex flex-wrap items-center justify-between gap-x-4 gap-y-1">
    <h3 class="eyebrow">{title}</h3>
    {#if headline}{@render headline()}{/if}
  </header>
  {#if error && !times.length}
    <ErrorState {error} {onretry} compact />
  {:else}
    {#if series.length > 0}
      <ul class="mb-1 flex flex-wrap gap-x-4 gap-y-1">
        {#each series as s (s.key)}
          {@const v = summarize(s.values)}
          <li class="flex items-center gap-1.5 text-[11px]">
            <span class="inline-block h-0.5 w-3" style="background: var({s.color}); {s.kind === 'dashed' ? 'background: repeating-linear-gradient(90deg, var(' + s.color + ') 0 3px, transparent 3px 5px)' : ''}" aria-hidden="true"></span>
            <span class="text-ink-2">{s.label}</span>
            {#if v != null}<span class="text-ink-3">{summaryLabel} <span class="mono-num text-ink">{format(v)}</span></span>{/if}
          </li>
        {/each}
      </ul>
    {/if}
    <TimeChart t={times} {series} {format} label={title} {height} {yMax} {stepSeconds} {markers} {onzoom} {loading} {integer} />
  {/if}
</section>
