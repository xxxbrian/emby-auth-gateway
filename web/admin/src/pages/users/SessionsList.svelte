<script lang="ts">
  // Gateway client sessions (signed-in apps/devices), optionally for one user.
  import { createInfiniteQuery } from '@tanstack/svelte-query';
  import { MonitorSmartphone } from '../../lib/icons';
  import Badge from '../../lib/components/ui/Badge.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import EmptyState from '../../lib/components/ui/EmptyState.svelte';
  import LoadMore from '../../lib/components/ui/LoadMore.svelte';
  import QueryState from '../../lib/components/ui/QueryState.svelte';
  import Segmented from '../../lib/components/ui/Segmented.svelte';
  import { api } from '../../lib/api/client.svelte';
  import { uniquePageItems } from '../../lib/api/queries';
  import type { SessionsPage } from '../../lib/api/types';
  import { dateTime, relative } from '../../lib/format';
  import { t } from '../../lib/i18n/index.svelte';
  import { href } from '../../lib/router.svelte';
  import { clockState } from '../../lib/time.svelte';
  import { revokeSession } from './UserActions';

  let { userId, showUser = true, onActiveCount }: {
    userId?: string;
    showUser?: boolean;
    onActiveCount?: (count: number) => void;
  } = $props();
  let scope = $state<'active' | 'all'>('active');

  const sessions = createInfiniteQuery(() => ({
    queryKey: ['sessions', 'list', userId ?? '', scope],
    placeholderData: undefined,
    initialPageParam: '',
    queryFn: ({ pageParam, signal }) =>
      api<SessionsPage>('/sessions', {
        query: { user_id: userId, active: scope === 'active' ? true : undefined, limit: 100, cursor: pageParam || undefined },
        signal,
      }),
    getNextPageParam: (last: SessionsPage) => (last.has_more ? last.next_cursor : undefined),
    refetchInterval: 30_000,
  }));

  let rows = $derived(uniquePageItems(sessions.data?.pages));
  let activeCount = $derived(sessions.data?.pages[0]?.active_count);
  $effect(() => {
    if (activeCount != null) onActiveCount?.(activeCount);
  });
</script>

<div class="mb-3 flex items-center justify-between gap-3">
  <p class="text-sm text-ink-3">{activeCount == null ? '—' : t('sessions.count', { n: activeCount })}</p>
  <Segmented size="sm" label={t('sessions.scope')} value={scope} onchange={(v) => (scope = v as 'active' | 'all')} items={[{ id: 'active', label: t('sessions.active') }, { id: 'all', label: t('common.all') }]} />
</div>

{#if sessions.error && !rows.length}
  <QueryState query={sessions} />
{:else if sessions.isPending}
  <div class="card h-40 animate-pulse"></div>
{:else if !rows.length}
  <div class="card"><EmptyState title={t('sessions.none')} compact /></div>
{:else}
  <ul class="card divide-y divide-line" aria-label={t('sessions.title')}>
    {#each rows as s (s.id)}
      <li class="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3 sm:px-5">
        <span class="flex size-9 shrink-0 items-center justify-center bg-surface-2 text-ink-2"><MonitorSmartphone class="size-4" /></span>
        <div class="min-w-0 flex-1 basis-48">
          <p class="truncate text-sm font-medium">{[s.client, s.device].filter(Boolean).join(' · ') || t('sessions.unknown_client')}</p>
          <p class="truncate text-xs text-ink-3">
            {#if showUser}<a class="link" href={href(`/users/${encodeURIComponent(s.gateway_user_id)}`)}>{s.gateway_username || s.gateway_user_id}</a> · {/if}
            {s.remote_ip || '—'}{s.version ? ` · v${s.version}` : ''}
          </p>
        </div>
        <div class="text-xs text-ink-3">
          <p>{t('sessions.signed_in', { time: relative(s.created, clockState.now) })}</p>
          <p title={dateTime(s.expires_at)}>{s.active ? t('sessions.expires', { time: relative(s.expires_at, clockState.now) }) : s.revoked_at ? t('sessions.revoked_at', { time: relative(s.revoked_at, clockState.now) }) : t('sessions.expired')}</p>
        </div>
        {#if s.active}
          <Badge tone="good" dot>{t('sessions.active')}</Badge>
          <Button size="sm" variant="danger-ghost" onclick={() => revokeSession(s.id, [s.gateway_username, s.client, s.device].filter(Boolean).join(' · '))}>{t('sessions.revoke')}</Button>
        {:else}
          <Badge>{t('sessions.inactive')}</Badge>
        {/if}
      </li>
    {/each}
  </ul>
  {#if sessions.error}
    <QueryState query={sessions} class="mt-3" />
  {:else}
    <LoadMore query={sessions} class="mt-3 flex justify-center" />
  {/if}
{/if}
