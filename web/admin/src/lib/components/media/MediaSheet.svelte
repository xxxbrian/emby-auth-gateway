<script lang="ts">
  import Notice from '../ui/Notice.svelte';
  // Global media detail sheet driven by ?media=&media_source= in the URL.
  // A temporarily unavailable catalogue is retried automatically within a
  // bounded budget; once it is spent the panel asks the reader to retry, so a
  // slow backend cannot leave an endless spinner. The panel also lists who
  // watched this item recently.
  import { createQuery } from '@tanstack/svelte-query';
  import { Copy, Check, Film, LoaderCircle } from '../../icons';
  import Button from '../ui/Button.svelte';
  import Sheet from '../ui/Sheet.svelte';
  import Badge from '../ui/Badge.svelte';
  import KeyValue from '../ui/KeyValue.svelte';
  import Skeleton from '../ui/Skeleton.svelte';
  import QueryState from '../ui/QueryState.svelte';
  import { api } from '../../api/client.svelte';
  import { queryClient } from '../../api/queries';
  import type { HistoryPlayback, MediaItem, Page } from '../../api/types';
  import { closeMedia, mediaDetailRetriesSpent, mediaDetailRetryDelay, mediaDetailState, mediaQueryKey, mergeMediaItem, recordDetailOutcome, selectedMedia } from '../../media.svelte';
  import { clock, dateTime, episode, relative } from '../../format';
  import { t, tx } from '../../i18n/index.svelte';
  import { href } from '../../router.svelte';

  let ref = $derived(selectedMedia());
  let copied = $state(false);
  let imgFailed = $state(false);

  // Detail answers share the row's cache key but are tracked independently:
  // batch summary writes renew the entry timestamp without answering the
  // detail. Freshness derives algebraically from the detail track so batch
  // writes can neither extend it nor spend the retry budget.
  const DETAIL_TTL = 60_000;
  const detail = createQuery<MediaItem>(() => ({
    queryKey: mediaQueryKey(ref?.id ?? '', ref?.source),
    enabled: !!ref?.id && !!ref?.source,
    placeholderData: undefined,
    staleTime: (q) => {
      const track = mediaDetailState(q.queryKey);
      if (!track.fetchedAt) return 0;
      return track.fetchedAt + DETAIL_TTL - q.state.dataUpdatedAt;
    },
    queryFn: async ({ signal, queryKey }) => {
      const [, source, id] = queryKey as [unknown, string, string];
      const data = await api<MediaItem>(`/media/items/${encodeURIComponent(id)}`, { query: { source_ref: source }, signal });
      // Missing and source-changed are authoritative answers; a transient
      // unavailable keeps the last usable entry on screen and retries.
      if (data.status === 'unavailable') {
        recordDetailOutcome(queryKey, 'retry');
        return mergeMediaItem(queryClient.getQueryData<MediaItem>(queryKey), data);
      }
      recordDetailOutcome(queryKey, 'usable');
      return data;
    },
    // A slow catalogue is retried on a bounded budget, independently of the
    // batch writes. HTTP failures stop the interval: the shared retry policy
    // already made its attempts, so the panel shows QueryState's manual retry.
    refetchInterval: (q) => (q.state.status === 'error' ? false : mediaDetailRetryDelay(q.queryKey)),
  }));

  // The retry budget is read through the query state so each answer (data or
  // error) re-evaluates it, and per source+id so switching items cannot borrow
  // the previous item's spent budget.
  let retriesSpent = $derived.by(() => {
    void detail.dataUpdatedAt;
    void detail.errorUpdatedAt;
    return mediaDetailRetriesSpent(mediaQueryKey(ref?.id ?? '', ref?.source));
  });

  let retryQuery = $derived({ error: detail.error, refetch: retryDetail });

  // A manual retry re-arms the budget and recovers in place; no page reload.
  function retryDetail() {
    recordDetailOutcome(mediaQueryKey(ref?.id ?? '', ref?.source), 'restart');
    void detail.refetch();
  }

  const watchers = createQuery(() => ({
    queryKey: ['history', 'playbacks', 'item', ref?.id ?? ''],
    enabled: !!ref?.id,
    queryFn: ({ signal }) => api<Page<HistoryPlayback>>('/history/playbacks', { query: { item_id: ref!.id, limit: 50 }, signal }),
  }));

  let item = $derived<MediaItem | undefined>(detail.data);
  // One row per viewer: how often and when they last watched.
  let viewers = $derived.by(() => {
    const byUser = new Map<string, { id: string; name: string; plays: number; last: string; device: string }>();
    for (const p of watchers.data?.items ?? []) {
      const v = byUser.get(p.user_id);
      if (v) v.plays++;
      else byUser.set(p.user_id, { id: p.user_id, name: p.username || p.user_id, plays: 1, last: p.started_at, device: p.device });
    }
    return [...byUser.values()];
  });
  let image = $derived(item?.image?.replace(/size=small/, 'size=large'));
  $effect(() => {
    void image;
    imgFailed = false;
  });

  async function copyId() {
    if (!ref) return;
    try {
      await navigator.clipboard.writeText(ref.id);
      copied = true;
      setTimeout(() => (copied = false), 1500);
    } catch {
      copied = false;
    }
  }

  let facts = $derived.by(() => {
    const out: { label: string; value: string; mono?: boolean }[] = [];
    if (!item) return out;
    if (item.type) out.push({ label: t('media.type'), value: tx(`media.kind.${item.type}`, item.type) });
    if (item.runtime_ticks) out.push({ label: t('media.runtime'), value: clock(item.runtime_ticks) });
    if (item.production_year) out.push({ label: t('media.year'), value: String(item.production_year) });
    if (item.container) out.push({ label: t('media.container'), value: item.container.toUpperCase() });
    if (item.community_rating != null) out.push({ label: t('media.rating'), value: `★ ${item.community_rating.toFixed(1)}` });
    if (item.official_rating) out.push({ label: t('media.official_rating'), value: item.official_rating });
    return out;
  });
</script>

<Sheet open={!!ref} onclose={closeMedia} title={t('media.details')} subtitle={item?.name}>
  {#if ref}
    <div class="flex gap-4">
      <div class="flex h-36 w-24 shrink-0 items-center justify-center overflow-hidden bg-surface-2 ring-1 ring-line sm:h-44 sm:w-30">
        {#if image && !imgFailed}
          <img src={image} alt={t('media.cover_for', { name: item?.name ?? '' })} class="h-full w-full object-cover" onerror={() => (imgFailed = true)} />
        {:else}
          <Film class="size-6 text-ink-3" />
        {/if}
      </div>
      <div class="min-w-0 flex-1">
        {#if item?.series_name}<p class="text-xs text-ink-3">{item.series_name} {episode(item.season_number, item.episode_number)}</p>{/if}
        <h3 class="mt-1 text-base leading-snug font-medium break-words">{item?.name || `#${ref.id}`}</h3>
        <div class="mt-2 flex flex-wrap gap-1.5">
          {#each item?.genres ?? [] as g (g)}<Badge>{g}</Badge>{/each}
        </div>
        {#if detail.isPending && !item?.name}
          <div class="mt-3 space-y-2"><Skeleton class="h-3 w-3/4" /><Skeleton class="h-3 w-1/2" /></div>
        {/if}
      </div>
    </div>

    {#if !ref.source}
      <Notice tone="neutral" class="mt-4">{t('media.no_source')}</Notice>
    {:else if detail.error}
      <QueryState query={retryQuery} class="mt-4" />
    {:else if item?.status === 'missing'}
      <Notice tone="neutral" class="mt-4">{t('media.status.missing_long')}</Notice>
    {:else if item?.status === 'source_changed'}
      <Notice tone="neutral" class="mt-4">{t('media.status.source_changed_long')}</Notice>
    {:else if retriesSpent}
      <Notice tone="warning" size="sm" role="alert" class="mt-4 flex flex-wrap items-center justify-between gap-x-3 gap-y-2">
        <span>{t('media.slow_catalogue_stopped')}</span>
        <Button size="sm" loading={detail.isFetching} onclick={retryDetail}>{t('common.retry')}</Button>
      </Notice>
    {:else if item?.status === 'unavailable'}
      <Notice tone="warning" size="sm" role="status" class="mt-4 flex items-center gap-2">
        <LoaderCircle class="size-4 shrink-0 animate-spin" />{t('media.slow_catalogue')}
      </Notice>
    {/if}

    {#if item?.overview}
      <p class="mt-5 text-sm leading-relaxed whitespace-pre-line text-ink-2">{item.overview}</p>
    {/if}

    {#if facts.length}
      <div class="mt-5"><KeyValue items={facts} cols={3} /></div>
    {/if}

    {#if item?.media_streams?.length}
      <h4 class="mt-6 mb-2 eyebrow">{t('media.streams')}</h4>
      <ul class="divide-y divide-line border border-line">
        {#each item.media_streams as s, i (i)}
          <li class="flex items-baseline gap-3 px-3 py-2 text-sm">
            <span class="w-16 shrink-0 text-xs text-ink-3">{s.type}</span>
            <span class="min-w-0 flex-1 truncate">
              {[s.codec?.toUpperCase(), s.width && s.height ? `${s.width}×${s.height}` : '', s.channels ? t('media.channels', { n: s.channels }) : '', s.language, s.title].filter(Boolean).join(' · ') || '—'}
            </span>
            {#if s.is_default}<Badge>{t('media.default')}</Badge>{/if}
            {#if s.is_external}<Badge>{t('media.external')}</Badge>{/if}
          </li>
        {/each}
      </ul>
    {/if}

    <h4 class="mt-6 mb-2 eyebrow">{t('media.recent_viewers')}</h4>
    {#if viewers.length}
      <ul class="divide-y divide-line border border-line">
        {#each viewers as v (v.id)}
          <li class="flex items-center justify-between gap-3 px-3 py-2 text-sm">
            <a class="link min-w-0 truncate" href={href(`/users/${encodeURIComponent(v.id)}`)}>{v.name}</a>
            <span class="shrink-0 text-xs text-ink-3">{t('summary.plays_n', { n: v.plays })} · {v.device} · {relative(v.last)}</span>
          </li>
        {/each}
      </ul>
    {:else}
      <p class="text-sm text-ink-3">{watchers.isPending ? t('common.loading') : t('media.no_viewers')}</p>
    {/if}

    <div class="mt-6 flex items-center justify-between gap-3 bg-surface-2 px-3 py-2">
      <code class="min-w-0 truncate text-xs text-ink-2">{t('media.item_id')}: {ref.id}</code>
      <button type="button" class="inline-flex items-center gap-1 text-xs font-medium text-ink-2 hover:text-ink" onclick={copyId}>
        {#if copied}<Check class="size-3.5" />{t('common.copied')}{:else}<Copy class="size-3.5" />{t('common.copy')}{/if}
      </button>
    </div>
    {#if item?.fetched_at}<p class="mt-2 text-xs text-ink-3">{t('media.fetched_at', { time: dateTime(item.fetched_at) })}</p>{/if}
  {/if}
</Sheet>
