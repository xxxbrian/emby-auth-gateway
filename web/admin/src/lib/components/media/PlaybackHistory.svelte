<script lang="ts">
  // Persisted playback history, newest first, with cursor paging. Used on the
  // Playback page (all users) and on a user's page (userId set).
  import { createInfiniteQuery } from '@tanstack/svelte-query';
  import { api } from '../../api/client.svelte';
  import { minuteBucket, uniquePageItems } from '../../api/queries';
  import type { HistoryPlayback, Page } from '../../api/types';
  import { bytes, dateTime, duration, relative, clock } from '../../format';
  import { t, tx } from '../../i18n/index.svelte';
  import { href, setQuery } from '../../router.svelte';
  import { clockState } from '../../time.svelte';
  import { cachedMedia } from '../../media.svelte';
  import MediaTitle from './MediaTitle.svelte';
  import Badge from '../ui/Badge.svelte';
  import LoadMore from '../ui/LoadMore.svelte';
  import EmptyState from '../ui/EmptyState.svelte';
  import QueryState from '../ui/QueryState.svelte';
  import Skeleton from '../ui/Skeleton.svelte';

  let { userId, search = '', from, to, rolling = false, showUser = true }: { userId?: string; search?: string; from?: Date; to?: Date; rolling?: boolean; showUser?: boolean } = $props();

  // Key and request share one bound pair: minute-aligned while rolling so a
  // preset refetches once per minute, exact for an absolute range.
  let bounds = $derived.by(() => {
    if (!from || !to) return { from: '', to: '' };
    if (rolling) return { from: minuteBucket(from), to: minuteBucket(to, 'ceil') };
    return { from: from.toISOString(), to: to.toISOString() };
  });
  const list = createInfiniteQuery(() => ({
    queryKey: ['history', 'playbacks', userId ?? '', search, bounds.from, bounds.to],
    // User detail has no rolling range. Refresh its loaded pages without changing the key.
    refetchInterval: userId && !from && !to ? 60_000 : false,
    initialPageParam: '',
    queryFn: ({ pageParam, signal }) =>
      api<Page<HistoryPlayback>>('/history/playbacks', {
        query: { user_id: userId, q: search, from: bounds.from || undefined, to: bounds.to || undefined, cursor: pageParam || undefined, limit: 50 },
        signal,
      }),
    getNextPageParam: (last: Page<HistoryPlayback>) => (last.has_more ? last.next_cursor : undefined),
  }));

  let rows = $derived(uniquePageItems(list.data?.pages));

  // Session span: first to last report, pauses included.
  function span(p: HistoryPlayback): number {
    return Math.max(0, (Date.parse(p.ended_at ?? p.last_seen_at) - Date.parse(p.started_at)) / 1000);
  }
  function progress(p: HistoryPlayback): string {
    const runtime = p.runtime_ticks || cachedMedia(p.item_id, p.source_ref)?.runtime_ticks || 0;
    if (!runtime) return clock(p.position_ticks);
    return `${Math.min(100, Math.round((p.position_ticks / runtime) * 100))}%`;
  }
  function open(p: HistoryPlayback) {
    setQuery({ playback: p.id }, { replace: false });
  }
</script>

{#if list.error && !rows.length}
  <QueryState query={list} />
{:else if list.isPending}
  <div class="card divide-y divide-line">
    {#each [0, 1, 2, 3] as i (i)}<div class="flex items-center gap-3 p-4"><Skeleton class="h-12 w-8" /><Skeleton class="h-4 w-1/2" /></div>{/each}
  </div>
{:else if !rows.length}
  <div class="card"><EmptyState title={t('history.empty')} /></div>
{:else}
  <div class="card overflow-hidden">
    <!-- Desktop table -->
    <table class="hidden w-full table-fixed text-sm md:table">
      <colgroup>
        <col class="w-[34%]" />
        {#if showUser}<col class="w-[15%]" />{/if}
        <col class="w-[14%]" />
        <col class="w-[10%]" />
        <col class="w-[8%]" />
        <col class="w-[10%]" />
        <col class="w-[13%]" />
      </colgroup>
      <thead class="border-b border-line bg-surface-2/60 text-left text-xs text-ink-3">
        <tr>
          <th class="px-4 py-2.5 font-medium">{t('history.col.title')}</th>
          {#if showUser}<th class="px-3 py-2.5 font-medium">{t('common.user')}</th>{/if}
          <th class="px-3 py-2.5 font-medium">{t('history.col.started')}</th>
          <th class="px-3 py-2.5 text-right font-medium">{t('history.col.session_span')}</th>
          <th class="px-3 py-2.5 text-right font-medium">{t('history.col.progress')}</th>
          <th class="px-3 py-2.5 font-medium">{t('playing.method')}</th>
          <th class="px-4 py-2.5 text-right font-medium">{t('history.col.data')}</th>
        </tr>
      </thead>
      <tbody class="divide-y divide-line">
        {#each rows as p (p.id)}
          <tr class="hover:bg-hover">
            <td class="overflow-hidden px-4 py-2.5"><MediaTitle id={p.item_id} source={p.source_ref} fallback={p.item_name} user={p.user_id} size="sm" /></td>
            {#if showUser}
              <td class="truncate px-3 py-2.5"><a class="link" href={href(`/users/${encodeURIComponent(p.user_id)}`)}>{p.username || p.user_id}</a><span class="block truncate text-xs text-ink-3">{p.device}</span></td>
            {/if}
            <td class="truncate px-3 py-2.5"><span title={dateTime(p.started_at, true)}>{dateTime(p.started_at)}</span>{#if !showUser}<span class="block text-xs text-ink-3">{p.device}</span>{/if}</td>
            <td class="num px-3 py-2.5 text-right whitespace-nowrap">
              {#if p.active}<Badge tone="accent" dot>{t('history.status.active')}</Badge>{:else}{duration(span(p))}{/if}
            </td>
            <td class="num px-3 py-2.5 text-right">{progress(p)}</td>
            <td class="truncate px-3 py-2.5">{#if p.play_method}{tx(`method.${p.play_method}`, p.play_method)}{:else}<span class="text-ink-3">—</span>{/if}</td>
            <td class="num px-4 py-2.5 text-right whitespace-nowrap">
              {p.bytes_out ? bytes(p.bytes_out) : '—'}
              <button type="button" class="ml-2 text-xs text-ink hover:underline" onclick={() => open(p)} aria-label={t('history.details_for', { name: p.item_name || p.item_id })}>{t('common.details')}</button>
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
    <!-- Mobile list -->
    <ul class="divide-y divide-line md:hidden">
      {#each rows as p (p.id)}
        <li class="space-y-2 p-4">
          <MediaTitle id={p.item_id} source={p.source_ref} fallback={p.item_name} user={p.user_id} />
          <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-ink-3">
            {#if showUser}<a class="link" href={href(`/users/${encodeURIComponent(p.user_id)}`)}>{p.username || p.user_id}</a>{/if}
            <span>{relative(p.started_at, clockState.now)}</span>
            <span>{p.active ? t('history.status.active') : duration(span(p))}</span>
            <span>{progress(p)}</span>
            <button type="button" class="ml-auto text-ink" onclick={() => open(p)}>{t('common.details')}</button>
          </div>
        </li>
      {/each}
    </ul>
  </div>
  {#if list.error}
    <QueryState query={list} class="mt-3" />
  {:else}
    <LoadMore query={list} class="mt-3 flex justify-center" />
  {/if}
{/if}
