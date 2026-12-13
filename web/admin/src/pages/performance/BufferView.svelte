<script lang="ts">
  import { createQuery, createInfiniteQuery } from '@tanstack/svelte-query';
  import { ChevronRight } from '../../lib/icons';
  import Card from '../../lib/components/ui/Card.svelte';
  import Stat from '../../lib/components/ui/Stat.svelte';
  import StatusDot from '../../lib/components/ui/StatusDot.svelte';
  import Progress from '../../lib/components/ui/Progress.svelte';
  import EmptyState from '../../lib/components/ui/EmptyState.svelte';
  import QueryState from '../../lib/components/ui/QueryState.svelte';
  import LoadMore from '../../lib/components/ui/LoadMore.svelte';
  import Segmented from '../../lib/components/ui/Segmented.svelte';
  import ChartCard from '../../lib/components/charts/ChartCard.svelte';
  import MediaTitle from '../../lib/components/media/MediaTitle.svelte';
  import StreamOutcome from '../../lib/components/media/StreamOutcome.svelte';
  import StallBadges from '../../lib/components/media/StallBadges.svelte';
  import { pick, bootMarkers } from '../../lib/components/charts/series';
  import StreamSheet from './StreamSheet.svelte';
  import { api } from '../../lib/api/client.svelte';
  import { metricsQuery, minuteBucket } from '../../lib/api/queries';
  import type { BufferStreamsPage, HistoryStream, Page } from '../../lib/api/types';
  import { live } from '../../lib/live.svelte';
  import { rollingRange, setAbsolute } from '../../lib/time.svelte';
  import { bytes, ms, num, relative, duration } from '../../lib/format';
  import { t } from '../../lib/i18n/index.svelte';
  import { router, setQuery } from '../../lib/router.svelte';
  import { bufferSummary, fill, streamState } from './buffer';

  let agg = $derived(live.frame?.overview.media_buffer);

  const streams = createQuery(() => ({
    queryKey: ['buffer', 'streams', live.frame?.overview.boot_id],
    queryFn: ({ signal }) => api<BufferStreamsPage>('/media-buffer/streams', { query: { limit: 200 }, signal }),
    refetchInterval: 3000,
    enabled: !!agg?.enabled,
  }));
  let limited = $derived(agg?.observation_completeness === 'limited'
    || (streams.data?.boot_id === live.frame?.overview.boot_id && streams.data?.observation_completeness === 'limited'));
  let summary = $derived(agg ? bufferSummary(agg, streams.data?.items.length ?? 0) : null);

  let range = $derived(rollingRange());
  const metrics = createQuery(() => ({ ...metricsQuery(range.from, range.to) }));
  let markers = $derived(bootMarkers(metrics.data));
  let step = $derived(metrics.data?.step_seconds ?? 60);

  // Problems first: an empty list is the healthy answer; "all" is opt-in.
  let outcome = $derived(router.route.query.get('outcome') === 'all' ? '' : 'errors');
  // The request bounds and the query key are the same values: minute-aligned
  // for rolling presets so the rolling clock cannot refetch inside a minute,
  // exact for absolute zooms.
  let bounds = $derived.by(() => {
    if (range.preset) return { from: minuteBucket(range.from), to: minuteBucket(range.to, 'ceil') };
    return { from: range.from.toISOString(), to: range.to.toISOString() };
  });
  const completed = createInfiniteQuery(() => ({
    queryKey: ['history', 'streams', outcome, bounds.from, bounds.to],
    initialPageParam: '',
    queryFn: ({ pageParam, signal }) =>
      api<Page<HistoryStream>>('/history/streams', { query: { outcome, from: bounds.from, to: bounds.to, cursor: pageParam || undefined, limit: 50 }, signal }),
    getNextPageParam: (last: Page<HistoryStream>) => (last.has_more ? last.next_cursor : undefined),
  }));
  let completedRows = $derived(completed.data?.pages.flatMap((p) => p.items) ?? []);

  function openStream(boot: string, id: string) {
    setQuery({ stream: `${boot}:${id}` }, { replace: false });
  }
</script>

{#if summary && agg}
  <div class="card mb-4 flex items-start gap-3 p-4" role="status">
    <span class="mt-1"><StatusDot tone={summary.tone} pulse={summary.tone === 'warning' || summary.tone === 'critical'} /></span>
    <div class="min-w-0">
      <p class="font-medium">{summary.title}</p>
      {#each summary.lines as line (line)}<p class="mt-0.5 text-sm text-ink-2">{line}</p>{/each}
      {#if limited}<p class="mt-1 text-xs text-ink-3">{t('buffer.limited')}</p>{/if}
    </div>
  </div>
{/if}

{#if agg?.enabled}
  <div class="mb-4 grid grid-cols-2 gap-3 lg:grid-cols-4">
    <Stat label={t('buffer.memory')} value={bytes(agg.owned_bytes + agg.private_base_bytes)} sub={t('buffer.of_budget', { budget: bytes(agg.hard_budget_bytes) })} />
    <Stat label={t('buffer.active')} value={num(agg.active_requests)} sub={agg.unobserved_active_requests ? t('buffer.unobserved', { n: agg.unobserved_active_requests }) : undefined} />
    <Stat label={t('buffer.needs_attention')} value={num(agg.warning_streams + agg.critical_streams)} tone={agg.critical_streams ? 'critical' : agg.warning_streams ? 'warning' : 'good'} sub={t('buffer.critical_n', { n: agg.critical_streams })} />
    <Stat label={t('buffer.queued')} value={bytes(agg.queued_bytes + agg.writing_bytes)} />
  </div>

  <Card title={t('buffer.live_streams')} padded={false} class="mb-4">
    {#if streams.error && !streams.data}
      <QueryState query={streams} class="p-4" />
    {:else if !streams.data?.items.length}
      <EmptyState title={t('buffer.no_streams')} compact />
    {:else}
      <ul class="divide-y divide-line">
        {#each streams.data.items as s (s.stream_id)}
          {@const st = streamState(s)}
          <li class="flex flex-col gap-2 px-4 py-3 sm:flex-row sm:items-center sm:gap-4 sm:px-5">
            <div class="min-w-0 sm:w-72 sm:shrink-0">
              <MediaTitle id={s.item_id} source={s.source_ref} size="sm" sub={`${s.username ?? '—'} · ${s.device ?? ''}`} />
            </div>
            <button type="button" class="flex min-w-0 flex-1 items-center gap-4 text-left hover:bg-hover sm:-my-1 sm:px-2 sm:py-1" onclick={() => openStream(s.boot_id, s.stream_id)} aria-label={t('buffer.stream_details', { id: s.stream_id })}>
              <div class="min-w-0 flex-1">
                <p class="flex items-center gap-2 text-sm"><StatusDot tone={st.tone} />{st.text}</p>
                <div class="mt-1.5 flex items-center gap-2">
                  <Progress value={fill(s)} label={t('buffer.fill_for', { id: s.stream_id })} tone={st.tone === 'good' ? 'accent' : st.tone === 'critical' ? 'critical' : st.tone === 'warning' ? 'warning' : 'neutral'} class="max-w-48" />
                  <span class="num text-[11px] text-ink-3">{bytes(s.queued_bytes)} {t('buffer.buffered')}</span>
                </div>
              </div>
              <div class="num hidden shrink-0 text-right text-xs text-ink-3 sm:block">
                <p>{bytes(s.bytes_written)}</p>
                <p>{duration(s.age_ms / 1000)}</p>
              </div>
              <ChevronRight class="size-4 shrink-0 text-ink-3" />
            </button>
          </li>
        {/each}
      </ul>
      {#if streams.data.has_more}<p class="px-5 py-2 text-xs text-ink-3">{t('buffer.more_streams')}</p>{/if}
    {/if}
  </Card>
{/if}

<div class="mb-4 grid gap-3 lg:grid-cols-2">
  <ChartCard
    title={t('buffer.chart.memory')}
    t={metrics.data?.t}
    series={pick(metrics.data, [
      { key: 'buffer_owned_bytes', label: 'buffer.chart.used_peak', color: '--series-1', kind: 'area' },
      { key: 'buffer_budget_bytes', label: 'buffer.chart.budget', color: '--series-7', kind: 'dashed' },
    ])}
    format={(v) => bytes(v, 0)}
    stepSeconds={step}
    {markers}
    onzoom={(a, b) => setAbsolute(a, b)}
    loading={metrics.isFetching && !metrics.isPending}
    error={metrics.error}
    onretry={() => metrics.refetch()}
  />
  <ChartCard
    title={t('buffer.chart.streams')}
    t={metrics.data?.t}
    series={pick(metrics.data, [
      { key: 'buffer_active', label: 'buffer.chart.active', color: '--series-1', kind: 'area' },
      { key: 'buffer_warning', label: 'buffer.chart.warning', color: '--series-4', kind: 'line' },
      { key: 'buffer_critical', label: 'buffer.chart.critical', color: '--series-8', kind: 'line' },
    ])}
    format={(v) => num(v)}
      integer
    stepSeconds={step}
    {markers}
    onzoom={(a, b) => setAbsolute(a, b)}
    loading={metrics.isFetching && !metrics.isPending}
    error={metrics.error}
    onretry={() => metrics.refetch()}
  />
  <ChartCard
    title={t('buffer.chart.waits')}
    t={metrics.data?.t}
    series={pick(metrics.data, [
      { key: 'buffer_upstream_stalls', label: 'buffer.chart.upstream_slow', color: '--series-1', kind: 'line' },
      { key: 'buffer_downstream_stalls', label: 'buffer.chart.client_slow', color: '--series-2', kind: 'line' },
      { key: 'buffer_contention', label: 'buffer.chart.memory_wait', color: '--series-3', kind: 'line' },
    ])}
    format={(v) => num(v)}
      integer
    stepSeconds={step}
    {markers}
    onzoom={(a, b) => setAbsolute(a, b)}
    loading={metrics.isFetching && !metrics.isPending}
    error={metrics.error}
    onretry={() => metrics.refetch()}
  />
  <ChartCard
    title={t('chart.bandwidth')}
    t={metrics.data?.t}
    series={pick(metrics.data, [
      { key: 'mbps_out', label: 'chart.avg_out', color: '--series-1', kind: 'area' },
      { key: 'mbps_in', label: 'chart.avg_in', color: '--series-3', kind: 'line' },
    ])}
    format={(v) => `${num(v, 1)} Mbps`}
    stepSeconds={step}
    {markers}
    onzoom={(a, b) => setAbsolute(a, b)}
    loading={metrics.isFetching && !metrics.isPending}
    error={metrics.error}
    onretry={() => metrics.refetch()}
  />
</div>

<Card title={t('buffer.completed')} padded={false}>
  {#snippet actions()}
    <Segmented
      size="sm"
      label={t('buffer.completed_filter')}
      value={outcome || 'all'}
      onchange={(v) => setQuery({ outcome: v === 'all' ? 'all' : null })}
      items={[
        { id: 'errors', label: t('buffer.problems_only') },
        { id: 'all', label: t('common.all') },
      ]}
    />
  {/snippet}
  {#if completed.error && !completedRows.length}
    <QueryState query={completed} class="p-4" />
  {:else if completed.isPending}
    <div class="h-32 animate-pulse"></div>
  {:else if !completedRows.length}
    <EmptyState title={outcome ? t('buffer.no_problems') : t('buffer.no_completed')} compact />
  {:else}
    <ul class="divide-y divide-line">
      {#each completedRows as s (s.id)}
        <li class="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3 sm:px-5">
          <div class="min-w-0 flex-1 basis-60">
            <MediaTitle id={s.item_id} source={s.source_ref} size="sm" sub={`${s.username || '—'} · ${relative(s.completed_at)}`} />
          </div>
          <StreamOutcome outcome={s.outcome} invariant={s.invariant_observed} />
          <span class="num text-xs text-ink-2">{bytes(s.bytes_written)} · {ms(s.duration_ms)}</span>
            <StallBadges waits={s.waits_ms} />
        </li>
      {/each}
    </ul>
    <LoadMore query={completed} class="flex justify-center border-t border-line p-3" />
  {/if}
</Card>

<StreamSheet />
