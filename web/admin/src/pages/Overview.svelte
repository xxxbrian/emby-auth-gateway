<script lang="ts">
  import { createQuery } from '@tanstack/svelte-query';
  import { ArrowRight, CircleAlert } from '../lib/icons';
  import PageHeader from '../lib/components/layout/PageHeader.svelte';
  import TimeRangePicker from '../lib/components/layout/TimeRangePicker.svelte';
  import Stat from '../lib/components/ui/Stat.svelte';
  import Card from '../lib/components/ui/Card.svelte';
  import StatusDot from '../lib/components/ui/StatusDot.svelte';
  import type { Tone } from '../lib/components/ui/Badge.svelte';
  import Sparkline from '../lib/components/charts/Sparkline.svelte';
  import ChartCard from '../lib/components/charts/ChartCard.svelte';
  import BarList from '../lib/components/charts/BarList.svelte';
  import NowPlaying from '../lib/components/media/NowPlaying.svelte';
  import MediaTitle from '../lib/components/media/MediaTitle.svelte';
  import EmptyState from '../lib/components/ui/EmptyState.svelte';
  import { pick, bootMarkers } from '../lib/components/charts/series';
  import { api } from '../lib/api/client.svelte';
  import { metricsQuery, minuteBucket } from '../lib/api/queries';
  import type { AuditPage, PlaybackSummary, SystemInfo } from '../lib/api/types';
  import { live } from '../lib/live.svelte';
  import { clockState, rollingRange, setAbsolute, syncRangeFromURL } from '../lib/time.svelte';
  import { compact, duration, mbps, ms, num, pct, relative, bytes, humanize } from '../lib/format';
  import { t, tx } from '../lib/i18n/index.svelte';
  import { href, router } from '../lib/router.svelte';

  $effect(() => {
    void router.route.query;
    syncRangeFromURL();
  });

  let range = $derived(rollingRange());

  const metrics = createQuery(() => ({ ...metricsQuery(range.from, range.to) }));
  // Same rule as the other history reads: key and request share one bound
  // pair, minute-aligned while rolling and exact for an absolute range.
  let bounds = $derived.by(() => {
    if (range.preset) return { from: minuteBucket(range.from), to: minuteBucket(range.to, 'ceil') };
    return { from: range.from.toISOString(), to: range.to.toISOString() };
  });
  const summary = createQuery(() => ({
    queryKey: ['history', 'summary', bounds.from, bounds.to],
    queryFn: ({ signal }) => api<PlaybackSummary>('/history/summary', { query: { from: bounds.from, to: bounds.to }, signal }),
  }));
  const system = createQuery(() => ({ queryKey: ['system'], queryFn: ({ signal }) => api<SystemInfo>('/system', { signal }), staleTime: 300_000 }));
  let minute = $derived(Math.floor(clockState.now / 60_000) * 60_000);
  const problems = createQuery(() => ({
    queryKey: ['audit', 'overview-errors', minute],
    queryFn: ({ signal }) =>
      api<AuditPage>('/audit', { query: { view: 'errors', limit: 5, from: new Date(minute - 86400_000).toISOString(), to: new Date(minute).toISOString() }, signal }),
  }));

  let ov = $derived(live.frame?.overview);
  let points = $derived(live.points);
  let pausedCount = $derived(live.frame?.playbacks.filter((p) => p.is_paused).length ?? 0);

  interface StatusItem {
    key: string;
    label: string;
    tone: Tone;
    value: string;
    href?: string;
  }

  let statuses = $derived.by<StatusItem[]>(() => {
    if (!ov) return [];
    const up = ov.upstream;
    const okAt = up.last_ok_at ? Date.parse(up.last_ok_at) : 0;
    const errAt = up.last_error_at ? Date.parse(up.last_error_at) : 0;
    const upstream: StatusItem = !okAt && !errAt
      ? { key: 'upstream', label: t('status.upstream'), tone: 'neutral', value: t('status.not_observed') }
      : errAt > okAt
        ? { key: 'upstream', label: t('status.upstream'), tone: 'critical', value: t('status.upstream_error', { kind: humanize(up.last_error_kind) || up.last_status_class || '' }) }
        : { key: 'upstream', label: t('status.upstream'), tone: 'good', value: t('status.upstream_ok', { latency: ms(up.last_latency_ms) }) };
    const authTone: Tone = up.auth_state === 'healthy' ? 'good' : up.auth_state === 'failing' ? 'critical' : 'neutral';
    const auth: StatusItem = {
      key: 'auth',
      label: t('status.auth'),
      tone: authTone,
      value: up.auth_state === 'healthy' ? t('status.auth_ok') : up.auth_state === 'failing' ? t('status.auth_failing', { reason: tx(`auth_error.${up.last_auth_error}`, humanize(up.last_auth_error)) }) : t('status.not_observed'),
      href: up.auth_state === 'failing' ? href('/system', { tab: 'upstream' }) : undefined,
    };
    const mb = ov.media_buffer;
    const bufferTone: Tone = mb.health === 'critical' ? 'critical' : mb.health === 'warning' ? 'warning' : mb.health === 'healthy' ? 'good' : 'neutral';
    const buffer: StatusItem = {
      key: 'buffer',
      label: t('status.buffer'),
      tone: bufferTone,
      value: !mb.enabled ? t('status.off') : mb.health === 'idle' ? t('status.buffer_idle') : mb.health === 'healthy' ? t('status.buffer_ok', { n: mb.active_requests }) : t('status.buffer_issues', { n: mb.warning_streams + mb.critical_streams }),
      href: href('/performance', { tab: 'buffer' }),
    };
    const tc = ov.transcoding;
    const conversion: StatusItem = {
      key: 'conversion',
      label: t('status.conversion'),
      tone: !tc?.enabled ? 'neutral' : tc.failed > 0 ? 'warning' : 'good',
      value: !tc?.enabled ? t('status.off') : t('status.conversion_value', { running: tc.running, limit: tc.worker_limit, queued: tc.queued }),
      href: href('/performance', { tab: 'transcoding' }),
    };
    const gateway: StatusItem = {
      key: 'gateway',
      label: t('status.gateway'),
      tone: ov.reliability.telemetry_drops > 0 || ov.reliability.userdata_write_fail_5m > 0 ? 'warning' : 'good',
      value: t('status.gateway_value', { uptime: duration(ov.uptime_sec), version: system.data?.version ?? '' }),
      href: href('/system', { tab: 'about' }),
    };
    return [upstream, auth, buffer, conversion, gateway];
  });

  const zoom = (from: Date, to: Date) => setAbsolute(from, to);
  let markers = $derived(bootMarkers(metrics.data));
  let step = $derived(metrics.data?.step_seconds ?? 60);
</script>

<PageHeader title={t('overview.title')}>
  {#snippet actions()}<TimeRangePicker />{/snippet}
</PageHeader>

<!-- Health at a glance -->
<section aria-label={t('overview.health')} class="card mb-4 grid grid-cols-1 divide-y divide-line sm:grid-cols-3 sm:divide-y-0 xl:grid-cols-5">
  {#if !ov}
    {#each [0, 1, 2, 3, 4] as i (i)}<div class="h-[58px] animate-pulse"></div>{/each}
  {:else}
    {#each statuses as s, i (s.key)}
      <svelte:element
        this={s.href ? 'a' : 'div'}
        href={s.href}
        class="flex min-w-0 items-center gap-3 px-4 py-3 {i > 0 ? 'sm:border-l sm:border-line' : ''} {i === 3 ? 'sm:border-l-0 xl:border-l' : ''} {i >= 3 ? 'sm:border-t xl:border-t-0' : ''} {s.href ? 'transition-colors hover:bg-hover' : ''}"
      >
        <StatusDot tone={s.tone} label={tx(`tone.${s.tone}`, s.tone)} />
        <div class="min-w-0 sm:flex-1">
          <p class="eyebrow truncate">{s.label}</p>
          <p class="mt-0.5 truncate text-[13px]">{s.value}</p>
        </div>
      </svelte:element>
    {/each}
  {/if}
</section>

<!-- Live numbers -->
<section aria-label={t('overview.live')} class="mb-6 grid grid-cols-2 gap-3 xl:grid-cols-4">
  <Stat label={t('kpi.playing')} value={num(live.frame?.playbacks.length ?? 0)} sub={pausedCount ? t('kpi.paused', { n: pausedCount }) : undefined} loading={!ov} href={href('/playback', { tab: 'now' })}>
    {#snippet chart()}<Sparkline values={points.map((p) => p.playbacks)} />{/snippet}
  </Stat>
  <Stat label={t('kpi.bandwidth')} value={mbps(ov?.traffic.mbps_out)} sub={t('kpi.inbound', { value: mbps(ov?.traffic.mbps_in) })} loading={!ov} href={href('/traffic')}>
    {#snippet chart()}<Sparkline values={points.map((p) => p.mbpsOut)} />{/snippet}
  </Stat>
  <Stat label={t('kpi.requests')} value={num(ov?.traffic.rps, 1)} unit="/s" sub={t('kpi.error_rate', { rate: pct(ov?.traffic.error_rate_15m) })} tone={ov && ov.traffic.error_rate_15m > 0.05 ? 'warning' : undefined} loading={!ov} href={href('/traffic', { tab: 'logs', view: 'errors' })}>
    {#snippet chart()}<Sparkline values={points.map((p) => p.rps)} />{/snippet}
  </Stat>
  <Stat label={t('kpi.clients')} value={num(ov?.capacity.active_sessions)} sub={t('kpi.streams', { n: ov?.capacity.active_media_transfers ?? 0 })} loading={!ov} href={href('/users', { tab: 'sessions' })} />
</section>

<!-- Now playing -->
<section class="mb-6" aria-labelledby="now-playing-title">
  <div class="mb-3 flex items-center justify-between">
    <h2 id="now-playing-title" class="eyebrow">{t('playing.title')}</h2>
    <a class="link inline-flex items-center gap-1 text-sm" href={href('/playback', { tab: 'now' })}>{t('common.view_all')}<ArrowRight class="size-3.5" /></a>
  </div>
  <NowPlaying limit={6} />
</section>

<!-- Trends -->
<section aria-labelledby="trends-title" class="mb-6">
  <div class="mb-3 flex items-baseline justify-between gap-3">
    <h2 id="trends-title" class="eyebrow">{t('overview.trends')}</h2>
  </div>
  <div class="grid gap-3 lg:grid-cols-2">
    <ChartCard
      title={t('chart.bandwidth')}
      t={metrics.data?.t}
      series={pick(metrics.data, [
        { key: 'mbps_out', label: 'chart.avg_out', color: '--series-1', kind: 'area' },
        { key: 'mbps_out_peak', label: 'chart.peak_out', color: '--series-2', kind: 'dashed' },
      ])}
      format={mbps}
      stepSeconds={step}
      {markers}
      onzoom={zoom}
      loading={metrics.isFetching && !metrics.isPending}
      error={metrics.error}
      onretry={() => metrics.refetch()}
    />
    <ChartCard
      title={t('chart.concurrency')}
      t={metrics.data?.t}
      series={pick(metrics.data, [
        { key: 'playbacks', label: 'chart.playbacks', color: '--series-1', kind: 'area' },
        { key: 'transfers', label: 'chart.transfers', color: '--series-3', kind: 'line' },
        { key: 'sessions', label: 'chart.sessions', color: '--series-7', kind: 'line' },
      ])}
      format={(v) => num(v)}
      integer
      stepSeconds={step}
      {markers}
      onzoom={zoom}
      loading={metrics.isFetching && !metrics.isPending}
      error={metrics.error}
      onretry={() => metrics.refetch()}
    />
    <ChartCard
      title={t('chart.requests')}
      t={metrics.data?.t}
      series={pick(metrics.data, [{ key: 'rps', label: 'chart.rps', color: '--series-1', kind: 'area' }])}
      format={(v) => `${num(v, v < 10 ? 2 : 0)}/s`}
      summary="avg"
      stepSeconds={step}
      {markers}
      onzoom={zoom}
      loading={metrics.isFetching && !metrics.isPending}
      error={metrics.error}
      onretry={() => metrics.refetch()}
    >
      {#snippet headline()}
        {#if metrics.data}<p class="num text-xs text-ink-3">{t('chart.total_requests', { n: compact(metrics.data.totals.requests), errors: compact(metrics.data.totals.errors) })}</p>{/if}
      {/snippet}
    </ChartCard>
    <ChartCard
      title={t('chart.upstream_latency')}
      t={metrics.data?.t}
      series={pick(metrics.data, [
        { key: 'upstream_latency_avg_ms', label: 'chart.avg', color: '--series-1', kind: 'area' },
        { key: 'upstream_latency_max_ms', label: 'chart.slowest', color: '--series-2', kind: 'dashed' },
      ])}
      format={ms}
      summary="avg"
      stepSeconds={step}
      {markers}
      onzoom={zoom}
      loading={metrics.isFetching && !metrics.isPending}
      error={metrics.error}
      onretry={() => metrics.refetch()}
    />
  </div>
</section>

<div class="grid gap-3 lg:grid-cols-3">
  <Card title={t('summary.title')} class="lg:col-span-2">
    {#if summary.data}
      {@const s = summary.data}
      <dl class="mb-5 grid grid-cols-2 gap-3 sm:grid-cols-4">
        {#each [{ l: t('summary.plays'), v: num(s.playbacks) }, { l: t('summary.session_span'), v: duration(s.span_seconds) }, { l: t('summary.viewers'), v: num(s.users) }, { l: t('summary.data_sent'), v: bytes(s.bytes_out) }] as kv (kv.l)}
          <div class="border border-line px-3 py-2.5">
            <dt class="eyebrow">{kv.l}</dt>
            <dd class="mono-num mt-1.5 text-lg">{kv.v}</dd>
          </div>
        {/each}
      </dl>
      {#if s.playbacks === 0}
        <EmptyState title={t('summary.empty')} compact />
      {:else}
        <div class="grid gap-6 md:grid-cols-2">
          <div>
            <h3 class="mb-3 eyebrow">{t('summary.top_viewers')}</h3>
            <BarList rows={s.top_users.map((u) => ({ id: u.id, label: u.label || u.id, value: u.span_seconds, display: duration(u.span_seconds), sub: t('summary.plays_n', { n: u.playbacks }), href: href(`/users/${encodeURIComponent(u.id)}`) }))} />
          </div>
          <div>
            <h3 class="mb-3 eyebrow">{t('summary.top_titles')}</h3>
            <ol class="space-y-2.5">
              {#each s.top_items as item (item.id)}
                <li class="flex items-center justify-between gap-3">
                  <MediaTitle id={item.id} source={item.source_ref} fallback={item.label} size="sm" />
                  <span class="num shrink-0 text-xs text-ink-2">{t('summary.plays_n', { n: item.playbacks })}</span>
                </li>
              {/each}
            </ol>
          </div>
        </div>
      {/if}
    {:else}
      <div class="h-40 animate-pulse bg-surface-2"></div>
    {/if}
  </Card>

  <Card title={t('problems.title')}>
    {#snippet actions()}<a class="link text-sm" href={href('/traffic', { tab: 'logs', view: 'errors' })}>{t('common.view_all')}</a>{/snippet}
    {#if problems.data?.items.length}
      <ul class="space-y-3">
        {#each problems.data.items as r (r.id)}
          <li>
            <a class="group flex gap-2.5" href={href('/traffic', { tab: 'logs', view: 'errors', record: r.id, window: '24h' })}>
              <CircleAlert class="mt-0.5 size-4 shrink-0 {r.severity === 'error' ? 'text-critical-ink' : 'text-warning-ink'}" />
              <span class="min-w-0">
                <span class="block truncate text-sm font-medium group-hover:underline">{tx(`event.${r.error_kind || r.event}`, humanize(r.error_kind || r.event))}</span>
                <span class="block truncate text-xs text-ink-3">{relative(r.created)}{r.path ? ` · ${r.method ?? ''} ${r.path}` : ''}</span>
              </span>
            </a>
          </li>
        {/each}
      </ul>
    {:else if problems.isPending}
      <div class="h-32 animate-pulse bg-surface-2"></div>
    {:else}
      <EmptyState title={t('problems.none')} compact />
    {/if}
  </Card>
</div>
