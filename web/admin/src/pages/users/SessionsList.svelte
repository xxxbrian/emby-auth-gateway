<script lang="ts">
  // Gateway client sessions (signed-in apps/devices), optionally for one user.
  import { createQuery } from '@tanstack/svelte-query';
  import { MonitorSmartphone } from '../../lib/icons';
  import Badge from '../../lib/components/ui/Badge.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import EmptyState from '../../lib/components/ui/EmptyState.svelte';
  import ErrorState from '../../lib/components/ui/ErrorState.svelte';
  import QueryState from '../../lib/components/ui/QueryState.svelte';
  import Segmented from '../../lib/components/ui/Segmented.svelte';
  import { api } from '../../lib/api/client.svelte';
  import type { ClientSession } from '../../lib/api/types';
  import { dateTime, relative } from '../../lib/format';
  import { t } from '../../lib/i18n/index.svelte';
  import { href } from '../../lib/router.svelte';
  import { revokeSession } from './UserActions';

  let { userId, showUser = true }: { userId?: string; showUser?: boolean } = $props();
  let scope = $state<'active' | 'all'>('active');

  const sessions = createQuery(() => ({
    queryKey: ['sessions', userId ?? ''],
    queryFn: ({ signal }) => api<{ items: ClientSession[] }>('/sessions', { query: { user_id: userId }, signal }),
    refetchInterval: 30_000,
  }));
  let rows = $derived((sessions.data?.items ?? []).filter((s) => scope === 'all' || s.active));
  let activeCount = $derived(sessions.data?.items.filter((s) => s.active).length ?? 0);
</script>

<div class="mb-3 flex items-center justify-between gap-3">
  <p class="text-sm text-ink-3">{t('sessions.count', { n: activeCount })}</p>
  <Segmented size="sm" label={t('sessions.scope')} value={scope} onchange={(v) => (scope = v as 'active' | 'all')} items={[{ id: 'active', label: t('sessions.active') }, { id: 'all', label: t('common.all') }]} />
</div>

{#if sessions.error && !sessions.data}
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
          <p>{t('sessions.signed_in', { time: relative(s.created) })}</p>
          <p title={dateTime(s.expires_at)}>{s.active ? t('sessions.expires', { time: relative(s.expires_at) }) : s.revoked_at ? t('sessions.revoked_at', { time: relative(s.revoked_at) }) : t('sessions.expired')}</p>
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
{/if}
