<script lang="ts">
  import Notice from '../ui/Notice.svelte';
  // Persisted playback detail (?playback=<id>): what was watched, how far,
  // how it was delivered, and every media stream that served it.
  import { createQuery } from '@tanstack/svelte-query';
  import Sheet from '../ui/Sheet.svelte';
  import KeyValue from '../ui/KeyValue.svelte';
  import Badge from '../ui/Badge.svelte';
  import QueryState from '../ui/QueryState.svelte';
  import Skeleton from '../ui/Skeleton.svelte';
  import MediaTitle from './MediaTitle.svelte';
  import { selectedMedia } from '../../media.svelte';
  import StreamOutcome from './StreamOutcome.svelte';
  import { api } from '../../api/client.svelte';
  import type { PlaybackDetail } from '../../api/types';
  import { bytes, clock, dateTime, duration, ms, time } from '../../format';
  import { t, tx } from '../../i18n/index.svelte';
  import { href, router, setQuery } from '../../router.svelte';
  import { cachedMedia } from '../../media.svelte';
  import StallBadges from './StallBadges.svelte';

  let id = $derived(router.route.query.get('playback'));
  const detail = createQuery(() => ({
    queryKey: ['history', 'playback', id],
    enabled: !!id,
    placeholderData: undefined,
    queryFn: ({ signal }) => api<PlaybackDetail>(`/history/playbacks/${encodeURIComponent(id!)}`, { signal }),
    refetchInterval: (q) => (q.state.data?.playback.active ? 10_000 : false),
  }));

  function close() {
    setQuery({ playback: null });
  }

  let p = $derived(detail.data?.playback);
  let runtime = $derived(p ? p.runtime_ticks || cachedMedia(p.item_id, p.source_ref)?.runtime_ticks || 0 : 0);
  let span = $derived(p ? (Date.parse(p.ended_at ?? p.last_seen_at) - Date.parse(p.started_at)) / 1000 : 0);
</script>

<Sheet open={!!id && !selectedMedia()} onclose={close} title={t('history.detail_title')} subtitle={p?.item_name} width="lg">
  {#if detail.error}
    <QueryState query={detail} />
  {:else if !p}
    <div class="space-y-3"><Skeleton class="h-14 w-2/3" /><Skeleton class="h-24 w-full" /></div>
  {:else}
    <MediaTitle id={p.item_id} source={p.source_ref} fallback={p.item_name} user={p.user_id} size="lg" />
    {#if runtime}
      <div class="mt-5">
        <div class="relative h-2 bg-surface-3" role="img" aria-label={t('history.watched_span', { from: clock(p.start_position_ticks), to: clock(p.position_ticks) })}>
          <div
            class="absolute inset-y-0 bg-accent"
            style="left: {Math.min(100, (p.start_position_ticks / runtime) * 100)}%; width: {Math.max(0.8, Math.min(100, ((p.position_ticks - p.start_position_ticks) / runtime) * 100))}%"
          ></div>
        </div>
        <div class="num mt-1.5 flex justify-between text-[11px] text-ink-3">
          <span>{t('history.from_to', { from: clock(p.start_position_ticks), to: clock(p.position_ticks) })}</span><span>{clock(runtime)}</span>
        </div>
      </div>
    {/if}
    <div class="mt-5">
      <KeyValue
        items={[
          { label: t('common.user'), snippet: userLink },
          { label: t('common.device'), value: p.device || '—' },
          { label: t('history.started'), value: dateTime(p.started_at, true) },
          { label: p.active ? t('history.last_report') : t('history.ended'), value: dateTime(p.ended_at ?? p.last_seen_at, true) },
          { label: t('history.session_span'), value: duration(span) },
          { label: t('playing.method'), value: p.play_method ? tx(`method.${p.play_method}`, p.play_method) : t('common.unknown') },
          { label: t('history.data_sent'), value: bytes(p.bytes_out) },
          { label: t('common.status'), snippet: status },
        ]}
      />
    </div>

    <h4 class="mt-7 mb-1 eyebrow">{t('history.streams')}</h4>
    {#if detail.data!.streams.length}
      <ul class="divide-y divide-line border border-line">
        {#each detail.data!.streams as s (s.id)}
            <li class="flex flex-wrap items-center gap-x-4 gap-y-1 px-3 py-2.5 text-sm">
            <span class="num w-16 shrink-0 text-xs text-ink-3">{time(s.completed_at, true)}</span>
            <StreamOutcome outcome={s.outcome} invariant={s.invariant_observed} />
            <span class="num text-xs text-ink-2">{bytes(s.bytes_written)} · {ms(s.duration_ms)}</span>
            <StallBadges waits={s.waits_ms} />
          </li>
        {/each}
      </ul>
    {:else}
      <Notice tone="muted" size="sm">{t('history.no_streams')}</Notice>
    {/if}
  {/if}
</Sheet>

{#snippet userLink()}
  {#if p}<a class="link" href={href(`/users/${encodeURIComponent(p.user_id)}`)}>{p.username || p.user_id}</a>{/if}
{/snippet}
{#snippet status()}
  {#if p}
    {#if p.active}<Badge tone="accent" dot>{t('history.status.active')}</Badge>
    {:else if p.end_reason === 'interrupted'}<Badge tone="warning">{t('history.status.interrupted')}</Badge>
    {:else}<Badge>{t('history.status.ended')}</Badge>{/if}
  {/if}
{/snippet}
