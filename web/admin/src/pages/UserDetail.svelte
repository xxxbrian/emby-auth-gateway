<script lang="ts">
  import { createInfiniteQuery, createQuery } from '@tanstack/svelte-query';
  import { ArrowLeft, KeyRound, LogOut, UserX, UserCheck, Heart } from '../lib/icons';
  import TabPanel from '../lib/components/ui/TabPanel.svelte';
  import Tabs from '../lib/components/ui/Tabs.svelte';
  import LoadMore from '../lib/components/ui/LoadMore.svelte';
  import Notice from '../lib/components/ui/Notice.svelte';
  import Button from '../lib/components/ui/Button.svelte';
  import Badge from '../lib/components/ui/Badge.svelte';
  import Progress from '../lib/components/ui/Progress.svelte';
  import Segmented from '../lib/components/ui/Segmented.svelte';
  import EmptyState from '../lib/components/ui/EmptyState.svelte';
  import QueryState from '../lib/components/ui/QueryState.svelte';
  import NowPlaying from '../lib/components/media/NowPlaying.svelte';
  import MediaTitle from '../lib/components/media/MediaTitle.svelte';
  import PlaybackHistory from '../lib/components/media/PlaybackHistory.svelte';
  import PlaybackSheet from '../lib/components/media/PlaybackSheet.svelte';
  import SessionsList from './users/SessionsList.svelte';
  import PasswordModal from './users/PasswordModal.svelte';
  import { revokeAll, toggleUser } from './users/UserActions';
  import { api } from '../lib/api/client.svelte';
  import type { Page, User, UserMediaRow } from '../lib/api/types';
  import { clock, dateTime, relative, episode } from '../lib/format';
  import { t } from '../lib/i18n/index.svelte';
  import { href, router, setQuery } from '../lib/router.svelte';

  let { id }: { id: string } = $props();

  const user = createQuery(() => ({ queryKey: ['users', id], queryFn: ({ signal }) => api<User>(`/users/${encodeURIComponent(id)}`, { signal }) }));
  let u = $derived(user.data);
  let tab = $derived(['library', 'devices'].includes(router.route.query.get('tab') ?? '') ? router.route.query.get('tab')! : 'activity');
  let view = $derived(['resume', 'favorites'].includes(router.route.query.get('view') ?? '') ? router.route.query.get('view')! : 'recent');
  let pwdUser = $state<User | null>(null);

  const library = createInfiniteQuery(() => ({
    queryKey: ['user-media', id, view],
    enabled: tab === 'library',
    initialPageParam: '',
    queryFn: ({ pageParam, signal }) => api<Page<UserMediaRow>>(`/users/${encodeURIComponent(id)}/media`, { query: { view, limit: 50, cursor: pageParam || undefined }, signal }),
    getNextPageParam: (last: Page<UserMediaRow>) => (last.has_more ? last.next_cursor : undefined),
  }));
  let mediaRows = $derived(library.data?.pages.flatMap((p) => p.items) ?? []);

  function mediaWarning(row: UserMediaRow) {
    if (row.orphaned) return t('user.orphaned');
    switch (row.metadata_status) {
      case 'identity_mismatch': return t('user.mismatch');
      case 'missing': return t('media.status.missing');
      case 'source_changed': return t('media.status.source_changed');
      case 'unavailable': return t('user.metadata_unavailable');
    }
  }
</script>

<a href={href('/users')} class="mb-4 inline-flex items-center gap-1.5 text-sm text-ink-3 hover:text-ink"><ArrowLeft class="size-4" />{t('users.back')}</a>

{#if user.error}
  <QueryState query={user} />
{:else if !u}
  <div class="card mb-5 h-24 animate-pulse"></div>
{:else}
  <div class="mb-5 flex flex-wrap items-center gap-4">
    <span class="flex size-10 shrink-0 items-center justify-center border border-line-strong font-mono text-base text-ink-2 uppercase">{u.username.slice(0, 1)}</span>
    <div class="min-w-0 flex-1">
      <div class="flex flex-wrap items-center gap-2">
        <h1 class="truncate text-lg font-medium">{u.username}</h1>
        {#if u.enabled}<Badge tone="good" dot>{t('users.enabled')}</Badge>{:else}<Badge dot>{t('users.disabled')}</Badge>{/if}
      </div>
      <p class="mt-0.5 text-sm text-ink-3"><span class="font-mono">{u.synthetic_user_id}</span> · {t('users.created_at', { time: dateTime(u.created) })}</p>
    </div>
    <div class="flex flex-wrap gap-2">
      <Button onclick={() => (pwdUser = u!)}>{#snippet icon()}<KeyRound class="size-4" />{/snippet}{t('users.reset_password')}</Button>
      <Button onclick={() => revokeAll(u!)}>{#snippet icon()}<LogOut class="size-4" />{/snippet}{t('users.revoke_all')}</Button>
      {#if u.enabled}
        <Button variant="danger-ghost" onclick={() => toggleUser(u!)}>{#snippet icon()}<UserX class="size-4" />{/snippet}{t('users.disable')}</Button>
      {:else}
        <Button variant="primary" onclick={() => toggleUser(u!)}>{#snippet icon()}<UserCheck class="size-4" />{/snippet}{t('users.enable')}</Button>
      {/if}
    </div>
  </div>

  {#if !/^[0-9a-f]{32}$/.test(u.synthetic_user_id)}
    <Notice tone="warning" size="sm" class="mb-5">{t('users.synthetic_legacy')}</Notice>
  {/if}

  <div class="mb-5"><NowPlaying userId={id} compact hideEmpty /></div>

  <div class="mb-4">
    <Tabs
      label={u.username}
      value={tab}
      onchange={(v) => setQuery({ tab: v === 'activity' ? null : v, view: null })}
      items={[
        { id: 'activity', label: t('user.tab.activity') },
        { id: 'library', label: t('user.tab.library') },
        { id: 'devices', label: t('user.tab.devices') },
      ]}
    />
  </div>

  <TabPanel {tab}>
    {#if tab === 'activity'}
      <PlaybackHistory userId={id} showUser={false} />
    {:else if tab === 'devices'}
      <SessionsList userId={id} showUser={false} />
    {:else}
      <div class="mb-3 flex flex-wrap items-center gap-3">
        <Segmented
          label={t('user.library')}
          value={view}
          onchange={(v) => setQuery({ view: v === 'recent' ? null : v })}
          items={[
            { id: 'recent', label: t('user.view.recent') },
            { id: 'resume', label: t('user.view.resume') },
            { id: 'favorites', label: t('user.view.favorites') },
          ]}
        />
        {#if mediaRows.some((row) => row.metadata_status === 'unavailable')}
          <Button size="sm" loading={library.isFetching} onclick={() => library.refetch()}>{t('common.retry')}</Button>
        {/if}
      </div>
      {#if library.error && !mediaRows.length}
        <QueryState query={library} />
      {:else if library.isPending}
        <div class="card h-40 animate-pulse"></div>
      {:else if !mediaRows.length}
        <div class="card"><EmptyState title={t(`user.empty.${view}` as 'user.empty.recent')} compact /></div>
      {:else}
        <ul class="card divide-y divide-line">
          {#each mediaRows as m (m.id)}
            {@const warning = mediaWarning(m)}
            <li class="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3 sm:px-5">
              <div class="min-w-0 flex-1 basis-56">
                <MediaTitle
                  id={m.source_ref && !warning ? m.item_id : null}
                  source={m.source_ref}
                  fallback={m.item_name || `#${m.item_id}`}
                  user={id}
                  size="sm"
                  sub={[m.series_name, episode(m.season_number, m.episode_number)].filter(Boolean).join(' · ') || undefined}
                />
                {#if warning}<p class="mt-1 text-xs text-warning-ink">{warning}</p>{/if}
              </div>
              <div class="w-40 shrink-0">
                {#if m.played}
                  <Badge tone="good">{t('user.watched')}</Badge>
                {:else if m.runtime_ticks}
                  <Progress value={m.position_ticks / m.runtime_ticks} label={t('playing.progress_for', { name: m.item_name })} />
                  <p class="num mt-1 text-[11px] text-ink-3">{clock(m.position_ticks)} / {clock(m.runtime_ticks)}</p>
                {:else}
                  <p class="text-xs text-ink-3">{m.position_ticks ? clock(m.position_ticks) : t('user.not_started')}</p>
                {/if}
              </div>
              <div class="flex w-28 shrink-0 items-center justify-end gap-2 text-xs text-ink-3">
                {#if m.is_favorite}<Heart class="size-3.5 fill-current text-series-8" aria-label={t('user.favorite')} />{/if}
                <span>{m.last_played_at ? relative(m.last_played_at) : t('user.not_played')}</span>
              </div>
            </li>
          {/each}
        </ul>
        <LoadMore query={library} class="mt-3 flex justify-center" />
      {/if}
    {/if}
  </TabPanel>
{/if}

<PasswordModal user={pwdUser} onclose={() => (pwdUser = null)} />
<PlaybackSheet />
