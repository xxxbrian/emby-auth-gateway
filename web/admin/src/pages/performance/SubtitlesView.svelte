<script lang="ts">
  import { createQuery } from '@tanstack/svelte-query';
  import Card from '../../lib/components/ui/Card.svelte';
  import Stat from '../../lib/components/ui/Stat.svelte';
  import Badge, { type Tone } from '../../lib/components/ui/Badge.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import Sheet from '../../lib/components/ui/Sheet.svelte';
  import EmptyState from '../../lib/components/ui/EmptyState.svelte';
  import Notice from '../../lib/components/ui/Notice.svelte';
  import ErrorState from '../../lib/components/ui/ErrorState.svelte';
  import QueryState from '../../lib/components/ui/QueryState.svelte';
  import { api } from '../../lib/api/client.svelte';
  import type { SubtitleJob, SubtitleSnapshot, SubtitleTrack } from '../../lib/api/types';
  import { bytes, dateTime, num, humanize, relative } from '../../lib/format';
  import { t, tx } from '../../lib/i18n/index.svelte';
  import { router, setQuery } from '../../lib/router.svelte';

  const snap = createQuery(() => ({
    queryKey: ['subtitles'],
    queryFn: ({ signal }) => api<SubtitleSnapshot>('/subtitles', { query: { limit: 32 }, signal }),
    refetchInterval: 4000,
  }));

  let s = $derived(snap.data);
  let selectedId = $derived(router.route.query.get('source'));
  let selected = $derived<SubtitleJob | undefined>(s?.jobs.find((j) => j.id === selectedId));

  function jobTone(state: string): Tone {
    return state === 'preparing' ? 'warning' : state === 'queued' ? 'warning' : 'neutral';
  }
  function readyCount(j: SubtitleJob) {
    return j.tracks.filter((tr) => tr.state === 'ready').length;
  }
  function trackTone(tr: SubtitleTrack): Tone {
    return tr.state === 'ready' ? 'good' : tr.state === 'unavailable' ? 'neutral' : ['probing', 'extracting', 'preparing', 'queued'].includes(tr.state) ? 'warning' : 'neutral';
  }
  function trackReason(tr: SubtitleTrack): string {
    if (tr.reason) return tx(`subtitles.reason.${tr.reason}`, humanize(tr.reason));
    if (tr.state === 'ready') return t('subtitles.track.ready');
    if (tr.state === 'unknown') return t('subtitles.track.unknown');
    if (['probing', 'extracting', 'preparing', 'queued'].includes(tr.state)) return t('subtitles.track.pending');
    return t('subtitles.track.hidden');
  }
</script>

<h2 class="sr-only">{t('performance.tab.subtitles')}</h2>
{#if snap.error && !s}
  <QueryState query={snap} />
{:else if s && !s.enabled}
  <Card title={t('subtitles.disabled')}>
    <p class="text-sm text-ink-2">{s.reason ? tx(`subtitles.reason.${s.reason}`, humanize(s.reason)) : t('subtitles.disabled_body')}</p>
  </Card>
{:else}
  <div class="mb-4 grid grid-cols-2 gap-3 lg:grid-cols-4">
    <Stat label={t('subtitles.workers')} value={s ? `${s.active} / ${s.workers}` : '—'} loading={!s} />
    <Stat label={t('subtitles.results')} value={bytes(s?.cache_bytes)} sub={t('buffer.of_budget', { budget: bytes(s?.cache_budget) })} loading={!s} />
    <Stat label={t('subtitles.ranges')} value={bytes(s?.source_cache_bytes)} sub={t('buffer.of_budget', { budget: bytes(s?.source_cache_budget) })} loading={!s} />
    <Stat label={t('subtitles.read')} value={bytes(s?.source_read_bytes)} sub={t('subtitles.reused', { bytes: bytes(s?.source_hit_bytes) })} loading={!s} />
  </div>
  {#if s && s.pending_tracks}
    <Notice>{t('subtitles.pending_summary', { pending: num(s.pending_tracks), ready: num(s.ready_tracks) })}</Notice>
  {/if}

  <Card title={t('subtitles.sources')} padded={false}>
    {#if !s?.jobs.length}
      <EmptyState title={t('subtitles.none')} compact />
    {:else}
      <ul class="divide-y divide-line">
        {#each s.jobs as j (j.id)}
          <li class="flex flex-col gap-2 px-4 py-3 sm:flex-row sm:items-center sm:gap-4 sm:px-5">
            <div class="min-w-0 flex-1">
              <p class="truncate text-sm font-medium">{j.source_name || t('subtitles.item', { id: j.item_id })}</p>
              <p class="text-xs text-ink-3">{bytes(j.source_size)} · {relative(j.updated_at)}</p>
            </div>
            <div class="flex items-center gap-2">
              <Badge tone={jobTone(j.state)}>{tx(`subtitles.state.${j.state}`, humanize(j.state))}</Badge>
              <span class="num text-xs text-ink-2">{t('subtitles.ready_n', { ready: readyCount(j), total: j.tracks.length })}</span>
              <span class="num text-xs text-ink-3">{t('subtitles.viewers_n', { n: j.viewers })}</span>
              <Button size="sm" variant="ghost" onclick={() => setQuery({ source: j.id }, { replace: false })} aria-label={t('subtitles.details_for', { name: j.source_name || j.item_id })}>{t('common.details')}</Button>
            </div>
          </li>
        {/each}
      </ul>
    {/if}
  </Card>
{/if}

<Sheet open={!!selectedId} onclose={() => setQuery({ source: null })} title={selected?.source_name || t('subtitles.detail_title')} subtitle={selected ? `${bytes(selected.source_size)} · ${dateTime(selected.created_at)}` : undefined} width="lg">
  <section aria-label={t('subtitles.tracks_region')}>
    {#if !selected}
      <p class="text-sm text-ink-3">{t('subtitles.gone')}</p>
    {:else if !selected.tracks.length}
      <EmptyState title={t('subtitles.no_tracks')} compact />
    {:else}
      <ul class="divide-y divide-line border border-line">
        {#each selected.tracks as tr (tr.index)}
          <li class="space-y-1.5 px-3 py-3">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <p class="text-sm font-medium"><span>{tr.name || tr.language || t('subtitles.track_n', { n: tr.index })}</span> <span class="text-xs font-normal text-ink-3">#{tr.index}{tr.language ? ` · ${tr.language}` : ''}</span></p>
              <Badge tone={trackTone(tr)} dot>{tx(`subtitles.state.${tr.state}`, humanize(tr.state))}</Badge>
            </div>
            <p class="text-xs text-ink-2">{trackReason(tr)}</p>
            <p class="num text-xs text-ink-3">
              {tr.mode === 'indexed' ? t('subtitles.mode.indexed') : tr.mode === 'upstream' ? t('subtitles.mode.upstream') : t('subtitles.mode.none')}
              {#if tr.bytes} · {bytes(tr.bytes)} · {t('subtitles.cues', { n: num(tr.cues) })}{/if}
              {#if tr.format} · {tr.format.toUpperCase()}{/if}
              · {tr.persistent ? t('subtitles.persistent') : t('subtitles.process_cache')}
            </p>
          </li>
        {/each}
      </ul>
    {/if}
  </section>
</Sheet>
