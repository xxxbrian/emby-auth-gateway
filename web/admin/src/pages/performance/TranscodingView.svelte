<script lang="ts">
  import Notice from '../../lib/components/ui/Notice.svelte';
  import { createQuery } from '@tanstack/svelte-query';
  import Card from '../../lib/components/ui/Card.svelte';
  import Stat from '../../lib/components/ui/Stat.svelte';
  import Badge, { type Tone } from '../../lib/components/ui/Badge.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import Sheet from '../../lib/components/ui/Sheet.svelte';
  import KeyValue from '../../lib/components/ui/KeyValue.svelte';
  import Segmented from '../../lib/components/ui/Segmented.svelte';
  import EmptyState from '../../lib/components/ui/EmptyState.svelte';
  import QueryState from '../../lib/components/ui/QueryState.svelte';
  import MediaTitle from '../../lib/components/media/MediaTitle.svelte';
  import { selectedMedia } from '../../lib/media.svelte';
  import { api, ApiError } from '../../lib/api/client.svelte';
  import type { TranscodeJob, TranscodeJobs } from '../../lib/api/types';
  import { bytes, clock, dateTime, num, relative, humanize } from '../../lib/format';
  import { t, tx } from '../../lib/i18n/index.svelte';
  import { router, setQuery } from '../../lib/router.svelte';

  let view = $derived(router.route.query.get('view') === 'recent' ? 'recent' : 'active');
  let jobId = $derived(router.route.query.get('job'));
  let bootParam = $derived(router.route.query.get('boot'));

  const jobs = createQuery(() => ({
    queryKey: ['transcoding', 'jobs'],
    queryFn: ({ signal }) => api<TranscodeJobs>('/transcoding/jobs', { query: { limit: 200 }, signal }),
    refetchInterval: 3000,
  }));
  const recent = createQuery(() => ({
    queryKey: ['transcoding', 'recent'],
    enabled: view === 'recent',
    queryFn: ({ signal }) => api<{ boot_id: string; items: TranscodeJob[] }>('/transcoding/recent', { query: { limit: 100 }, signal }),
    refetchInterval: 10_000,
  }));
  const detail = createQuery(() => ({
    queryKey: ['transcoding', 'job', jobId, bootParam],
    enabled: !!jobId,
    placeholderData: undefined,
    retry: false,
    queryFn: ({ signal }) => api<{ boot_id: string; job: TranscodeJob }>(`/transcoding/jobs/${encodeURIComponent(jobId!)}`, { query: { boot_id: bootParam || jobs.data?.boot_id }, signal }),
    refetchInterval: (q) => (q.state.error ? false : 2000),
  }));

  let agg = $derived(jobs.data?.aggregate);
  let rows = $derived(view === 'recent' ? (recent.data?.items ?? []) : (jobs.data?.items ?? []));
  let job = $derived(detail.data?.job);

  function stateTone(s: string): Tone {
    return s === 'failed' ? 'critical' : s === 'producing' ? 'accent' : s === 'queued' || s === 'preparing' ? 'warning' : 'neutral';
  }
  function channels(n: number): string {
    return n === 6 ? '5.1' : n === 8 ? '7.1' : n === 2 ? t('conversion.stereo') : n === 1 ? t('conversion.mono') : n ? `${n}ch` : '';
  }
  function open(j: TranscodeJob) {
    setQuery({ job: j.id, boot: jobs.data?.boot_id ?? null }, { replace: false });
  }
</script>

{#if jobs.error && !jobs.data}
  <QueryState query={jobs} />
{:else if agg && !agg.enabled}
  <Card title={t('conversion.disabled')}><p class="text-sm text-ink-2">{t('conversion.disabled_body')}</p></Card>
{:else}
  <div class="mb-4 grid grid-cols-2 gap-3 lg:grid-cols-4">
    <Stat label={t('conversion.workers')} value={agg ? `${agg.running} / ${agg.worker_limit}` : '—'} sub={t('conversion.queued_n', { n: agg?.queued ?? 0 })} loading={!agg} />
    <Stat label={t('conversion.cache')} value={bytes(agg?.cache_bytes)} sub={t('buffer.of_budget', { budget: bytes(agg?.cache_budget_bytes) })} loading={!agg} />
    <Stat label={t('conversion.hits')} value={num(agg?.cache_hits)} sub={t('conversion.evictions', { n: agg?.cache_evictions ?? 0 })} loading={!agg} />
    <Stat label={t('conversion.failed')} value={num(agg?.failed)} tone={agg?.failed ? 'warning' : 'good'} sub={agg?.ffmpeg_version ? `FFmpeg ${agg.ffmpeg_version}` : ''} loading={!agg} />
  </div>

  <Card title={t('conversion.tasks')} padded={false}>
    {#snippet actions()}
      <Segmented
        size="sm"
        label={t('conversion.tasks')}
        value={view}
        onchange={(v) => setQuery({ view: v === 'active' ? null : v })}
        items={[
          { id: 'active', label: t('conversion.active') },
          { id: 'recent', label: t('conversion.recent') },
        ]}
      />
    {/snippet}
    {#if !rows.length}
      <EmptyState title={view === 'recent' ? t('conversion.no_recent') : t('conversion.none')} compact />
    {:else}
      <ul class="divide-y divide-line">
        {#each rows as j (j.id)}
          <li class="flex flex-col gap-2 px-4 py-3 sm:flex-row sm:items-center sm:gap-4 sm:px-5">
            <div class="min-w-0 sm:w-72 sm:shrink-0"><MediaTitle id={j.item_id} source={j.source_ref} fallback={j.item_name} size="sm" sub={`${j.username} · ${j.device}`} /></div>
            <div class="min-w-0 flex-1 text-sm">
              <p class="num">{j.audio_source?.toUpperCase()} {channels(j.audio_source_channels)} → {j.audio_output?.toUpperCase()} {channels(j.audio_output_channels)}</p>
              <p class="truncate text-xs text-ink-3">{tx(`conversion.reason.${j.reason}`, humanize(j.reason))}</p>
            </div>
            <div class="flex items-center gap-2">
              <Badge tone={stateTone(j.state)} dot>{tx(`conversion.state.${j.state}`, humanize(j.state))}</Badge>
              {#if j.paused}<Badge>{t('playing.paused')}</Badge>{/if}
              <span class="num text-xs text-ink-3">{bytes(j.cache_bytes)}</span>
              <Button size="sm" variant="ghost" onclick={() => open(j)} aria-label={t('conversion.details_for', { name: j.item_name || j.item_id })}>{t('common.details')}</Button>
            </div>
          </li>
        {/each}
      </ul>
    {/if}
  </Card>
{/if}

<Sheet open={!!jobId && !selectedMedia()} onclose={() => setQuery({ job: null, boot: null })} title={t('conversion.detail_title')} subtitle={job?.item_name} width="lg">
  <section aria-label={t('conversion.detail_region')}>
    {#if detail.error}
      <Notice tone="neutral" size="sm" role="status">
        {detail.error instanceof ApiError && detail.error.code === 'stale_boot' ? t('conversion.stale_boot') : t('conversion.gone')}
      </Notice>
    {:else if !job}
      <div class="h-40 animate-pulse bg-surface-2"></div>
    {:else}
      <MediaTitle id={job.item_id} source={job.source_ref} fallback={job.item_name} size="lg" sub={job.source_name} />
      <p class="mt-4 text-sm text-ink-2">{tx(`conversion.reason.${job.reason}`, humanize(job.reason))}</p>
      {#if job.failure}<Notice tone="critical" size="sm" class="mt-2">{tx(`conversion.reason.${job.failure}`, humanize(job.failure))}</Notice>{/if}

      <div class="mt-5">
        <div class="mb-1.5 flex justify-between text-xs text-ink-2">
          <span>{t('conversion.generation')}</span><span class="num">{clock(job.produced_ticks)} / {clock(job.duration_ticks)}</span>
        </div>
        <div class="relative h-3 overflow-hidden bg-surface-3" role="img" aria-label={t('conversion.ranges_label')}>
          {#each job.ranges as r, i (i)}
            <div class="absolute inset-y-0 bg-accent/60" style="left: {(r.start_ticks / Math.max(1, job.duration_ticks)) * 100}%; width: {Math.max(0.4, ((r.end_ticks - r.start_ticks) / Math.max(1, job.duration_ticks)) * 100)}%"></div>
          {/each}
          {#if job.position_ticks != null}
            <div class="absolute inset-y-0 w-0.5 bg-ink" style="left: {(job.position_ticks / Math.max(1, job.duration_ticks)) * 100}%"></div>
          {/if}
        </div>
        <p class="mt-1.5 text-xs text-ink-3">{t('conversion.generation_note')}</p>
        {#if job.ranges_truncated}<p class="text-xs text-ink-3">{t('conversion.ranges_truncated')}</p>{/if}
      </div>

      <div class="mt-5">
        <KeyValue
          items={[
            { label: t('conversion.state'), value: tx(`conversion.state.${job.state}`, humanize(job.state)) },
            { label: t('conversion.position'), value: job.position_ticks != null ? `${clock(job.position_ticks)}${job.position_at ? ` · ${relative(job.position_at)}` : ''}` : t('common.unknown') },
            { label: t('conversion.requested'), value: clock(job.requested_ticks) },
            { label: t('conversion.produced'), value: clock(job.produced_ticks) },
            { label: t('conversion.speed'), value: job.speed != null ? `${job.speed.toFixed(1)}×` : '—' },
            { label: t('conversion.runs'), value: num(job.runs) },
            { label: 'CPU', value: job.cpu_percent != null ? `${job.cpu_percent.toFixed(0)}%` : '—' },
            { label: t('conversion.memory'), value: bytes(job.rss_bytes) },
            { label: t('conversion.cached'), value: `${bytes(job.cache_bytes)} · ${t('conversion.segments', { n: job.cached_segments })}` },
            { label: t('conversion.created'), value: dateTime(job.created_at, true) },
          ]}
        />
      </div>
      <p class="mt-4 font-mono text-xs text-ink-3">{job.id}</p>
    {/if}
  </section>
</Sheet>
