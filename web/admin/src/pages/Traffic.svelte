<script lang="ts">
  import { createQuery } from '@tanstack/svelte-query';
  import PageHeader from '../lib/components/layout/PageHeader.svelte';
  import TimeRangePicker from '../lib/components/layout/TimeRangePicker.svelte';
  import TabPanel from '../lib/components/ui/TabPanel.svelte';
  import Tabs from '../lib/components/ui/Tabs.svelte';
  import ChartCard from '../lib/components/charts/ChartCard.svelte';
  import { pick, bootMarkers } from '../lib/components/charts/series';
  import LogsView from './traffic/LogsView.svelte';
  import { metricsQuery } from '../lib/api/queries';
  import { rollingRange, setAbsolute, syncRangeFromURL } from '../lib/time.svelte';
  import { bytes, compact, duration, mbps, ms, num, pct } from '../lib/format';
  import { t } from '../lib/i18n/index.svelte';
  import { router, setQuery } from '../lib/router.svelte';

  let tab = $derived(router.route.query.get('tab') === 'logs' || router.route.query.get('view') ? 'logs' : 'charts');

  $effect(() => {
    void router.route.query;
    if (tab === 'charts') syncRangeFromURL();
  });
  let range = $derived(rollingRange());
  const metrics = createQuery(() => ({ ...metricsQuery(range.from, range.to), enabled: tab === 'charts' }));
  let m = $derived(metrics.data);
  let markers = $derived(bootMarkers(m));
  let step = $derived(m?.step_seconds ?? 60);
  let loading = $derived(metrics.isFetching && !metrics.isPending);
  const zoom = (a: Date, b: Date) => setAbsolute(a, b);
  const count = (v: number) => num(v, v < 10 ? 1 : 0);
</script>

<PageHeader title={t('traffic.title')}>
  {#snippet actions()}{#if tab === 'charts'}<TimeRangePicker />{/if}{/snippet}
</PageHeader>

<div class="mb-4">
  <Tabs
    label={t('traffic.title')}
    value={tab}
    onchange={(id) => setQuery(id === 'logs' ? { tab: 'logs' } : { tab: null, view: null, record: null })}
    items={[
      { id: 'charts', label: t('traffic.tab.charts') },
      { id: 'logs', label: t('traffic.tab.logs') },
    ]}
  />
</div>

<TabPanel {tab}>
  {#if tab === 'logs'}
    <LogsView />
  {:else}
    <dl class="mb-4 grid grid-cols-2 gap-3 lg:grid-cols-5">
      {#each [
        { l: t('traffic.total_requests'), v: compact(m?.totals.requests) },
        { l: t('traffic.error_ratio'), v: m && m.totals.requests ? pct(m.totals.errors / m.totals.requests) : '—' },
        { l: t('traffic.data_out'), v: bytes(m?.totals.bytes_out) },
        { l: t('traffic.upstream_avg'), v: m?.totals.upstream_requests ? ms(m.totals.upstream_latency_avg_ms) : '—' },
        { l: t('traffic.coverage'), v: m ? duration(m.totals.covered_minutes * 60) : '—' },
      ] as kv (kv.l)}
        <div class="card px-4 py-3">
          <dt class="eyebrow">{kv.l}</dt>
          <dd class="mono-num mt-1.5 text-lg">{kv.v}</dd>
        </div>
      {/each}
    </dl>

    <div class="grid gap-3 lg:grid-cols-2">
      <ChartCard title={t('chart.bandwidth_out')} t={m?.t} series={pick(m, [{ key: 'mbps_out', label: 'chart.avg', color: '--series-1', kind: 'area' }, { key: 'mbps_out_peak', label: 'chart.peak_1s', color: '--series-2', kind: 'dashed' }])} format={mbps} stepSeconds={step} {markers} onzoom={zoom} {loading} error={metrics.error} onretry={() => metrics.refetch()} />
      <ChartCard title={t('chart.bandwidth_in')} t={m?.t} series={pick(m, [{ key: 'mbps_in', label: 'chart.avg', color: '--series-3', kind: 'area' }, { key: 'mbps_in_peak', label: 'chart.peak_1s', color: '--series-2', kind: 'dashed' }])} format={mbps} stepSeconds={step} {markers} onzoom={zoom} {loading} error={metrics.error} />
      <ChartCard title={t('chart.requests')} t={m?.t} series={pick(m, [{ key: 'rps', label: 'chart.rps', color: '--series-1', kind: 'area' }])} format={(v) => `${num(v, v < 10 ? 2 : 0)}/s`} summary="avg" stepSeconds={step} {markers} onzoom={zoom} {loading} error={metrics.error} />
      <ChartCard title={t('chart.errors')} t={m?.t} series={pick(m, [{ key: 'errors_per_min', label: 'chart.errors_per_min', color: '--series-8', kind: 'area' }, { key: 'rejects_per_min', label: 'chart.rejects_per_min', color: '--series-4', kind: 'line' }])} format={count} stepSeconds={step} {markers} onzoom={zoom} {loading} error={metrics.error} />
      <ChartCard title={t('chart.error_rate')} t={m?.t} series={pick(m, [{ key: 'error_rate', label: 'chart.error_rate_series', color: '--series-8', kind: 'area' }, { key: 'upstream_error_rate', label: 'chart.upstream_error_rate', color: '--series-2', kind: 'line' }])} format={(v) => pct(v)} summary="avg" stepSeconds={step} {markers} onzoom={zoom} {loading} error={metrics.error} />
      <ChartCard title={t('chart.upstream_latency')} t={m?.t} series={pick(m, [{ key: 'upstream_latency_avg_ms', label: 'chart.avg', color: '--series-1', kind: 'area' }, { key: 'upstream_latency_max_ms', label: 'chart.slowest', color: '--series-2', kind: 'dashed' }])} format={ms} summary="avg" stepSeconds={step} {markers} onzoom={zoom} {loading} error={metrics.error} />
      <ChartCard title={t('chart.reliability')} t={m?.t} series={pick(m, [{ key: 'userdata_fails_per_min', label: 'chart.userdata_fails', color: '--series-7', kind: 'line' }, { key: 'overlay_fails_per_min', label: 'chart.overlay_fails', color: '--series-5', kind: 'line' }])} format={count} stepSeconds={step} {markers} onzoom={zoom} {loading} error={metrics.error} />
    </div>
  {/if}
</TabPanel>
