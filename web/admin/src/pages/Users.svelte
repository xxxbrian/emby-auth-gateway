<script lang="ts">
  import { createQuery } from '@tanstack/svelte-query';
  import { DropdownMenu } from 'bits-ui';
  import { Plus, Search, Ellipsis, KeyRound, LogOut, UserX, UserCheck, ChevronRight } from '../lib/icons';
  import PageHeader from '../lib/components/layout/PageHeader.svelte';
  import Tabs from '../lib/components/ui/Tabs.svelte';
  import Button from '../lib/components/ui/Button.svelte';
  import Badge from '../lib/components/ui/Badge.svelte';
  import Modal from '../lib/components/ui/Modal.svelte';
  import EmptyState from '../lib/components/ui/EmptyState.svelte';
  import ErrorState from '../lib/components/ui/ErrorState.svelte';
  import SessionsList from './users/SessionsList.svelte';
  import PasswordModal from './users/PasswordModal.svelte';
  import { revokeAll, toggleUser } from './users/UserActions';
  import { api, ApiError } from '../lib/api/client.svelte';
  import { queryClient } from '../lib/api/queries';
  import type { ClientSession, User } from '../lib/api/types';
  import { live } from '../lib/live.svelte';
  import { relative } from '../lib/format';
  import { errorText, toast } from '../lib/ui.svelte';
  import { t } from '../lib/i18n/index.svelte';
  import { href, router, setQuery } from '../lib/router.svelte';

  let tab = $derived(router.route.query.get('tab') === 'sessions' ? 'sessions' : 'users');
  let search = $state('');

  const users = createQuery(() => ({ queryKey: ['users'], queryFn: ({ signal }) => api<{ items: User[] }>('/users', { signal }) }));
  const sessions = createQuery(() => ({ queryKey: ['sessions', ''], queryFn: ({ signal }) => api<{ items: ClientSession[] }>('/sessions', { signal }) }));

  let activeByUser = $derived.by(() => {
    const m = new Map<string, number>();
    for (const s of sessions.data?.items ?? []) if (s.active) m.set(s.gateway_user_id, (m.get(s.gateway_user_id) ?? 0) + 1);
    return m;
  });
  let watching = $derived(new Set(live.frame?.playbacks.map((p) => p.user_id) ?? []));
  let rows = $derived((users.data?.items ?? []).filter((u) => !search || `${u.username} ${u.synthetic_user_id}`.toLowerCase().includes(search.toLowerCase())));

  // Create user
  let creating = $state(false);
  let form = $state({ username: '', password: '', synthetic: '' });
  let syntheticTouched = $state(false);
  let createError = $state('');
  let busy = $state(false);
  let pwdUser = $state<User | null>(null);

  function openCreate() {
    form = { username: '', password: '', synthetic: '' };
    syntheticTouched = false;
    createError = '';
    creating = true;
  }
  function onUsername(v: string) {
    form.username = v;
    if (!syntheticTouched) form.synthetic = v.trim().toLowerCase().replace(/[^a-z0-9_-]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 80);
  }
  async function create(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    createError = '';
    try {
      const u = await api<User>('/users', { method: 'POST', body: { username: form.username.trim(), password: form.password, synthetic_user_id: form.synthetic.trim() } });
      toast('success', t('users.created', { name: u.username }));
      creating = false;
      void queryClient.invalidateQueries({ queryKey: ['users'] });
    } catch (err) {
      createError = err instanceof ApiError && err.status === 409 ? t('users.exists') : err instanceof ApiError && err.data?.password ? t('users.password_short') : errorText(err);
    } finally {
      busy = false;
    }
  }
</script>

<PageHeader title={t('users.title')}>
  {#snippet actions()}
    <Button variant="primary" onclick={openCreate}>{#snippet icon()}<Plus class="size-4" />{/snippet}{t('users.create')}</Button>
  {/snippet}
</PageHeader>

<div class="mb-4">
  <Tabs
    label={t('users.title')}
    value={tab}
    onchange={(id) => setQuery({ tab: id === 'users' ? null : id })}
    items={[
      { id: 'users', label: t('users.tab.users'), count: users.data?.items.length ?? null },
      { id: 'sessions', label: t('users.tab.sessions'), count: sessions.data?.items.filter((s) => s.active).length ?? null },
    ]}
  />
</div>

{#if tab === 'sessions'}
  <SessionsList />
{:else}
  <div class="relative mb-3 max-w-md">
    <Search class="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-ink-3" />
    <input class="field pl-9" type="search" placeholder={t('users.search')} aria-label={t('users.search')} bind:value={search} />
  </div>
  {#if users.error && !users.data}
    <ErrorState error={users.error} onretry={() => users.refetch()} />
  {:else if users.isPending}
    <div class="card h-48 animate-pulse"></div>
  {:else if !rows.length}
    <div class="card"><EmptyState title={search ? t('users.no_match') : t('users.none')} /></div>
  {:else}
    <ul class="card divide-y divide-line" aria-label={t('users.tab.users')}>
      {#each rows as u (u.id)}
        <li class="flex items-center gap-3 px-4 py-3 sm:px-5">
          <a href={href(`/users/${encodeURIComponent(u.id)}`)} class="group flex min-w-0 flex-1 items-center gap-3">
            <span class="flex size-9 shrink-0 items-center justify-center border border-line-strong font-mono text-xs text-ink-2 uppercase">{u.username.slice(0, 1)}</span>
            <span class="min-w-0">
              <span class="flex items-center gap-2">
                <span class="truncate text-sm font-medium group-hover:underline">{u.username}</span>
                {#if watching.has(u.id)}<Badge tone="accent">{t('users.watching')}</Badge>{/if}
              </span>
              <span class="block truncate text-xs text-ink-3">{u.synthetic_user_id} · {t('users.created_at', { time: relative(u.created) })}</span>
            </span>
          </a>
          <span class="hidden text-xs text-ink-3 sm:block">{t('users.devices_n', { n: activeByUser.get(u.id) ?? 0 })}</span>
          {#if u.enabled}<Badge tone="good" dot>{t('users.enabled')}</Badge>{:else}<Badge tone="neutral" dot>{t('users.disabled')}</Badge>{/if}
          <DropdownMenu.Root>
            <DropdownMenu.Trigger class="inline-flex size-8 items-center justify-center text-ink-3 hover:bg-hover hover:text-ink" aria-label={t('users.actions_for', { name: u.username })}>
              <Ellipsis class="size-4" />
            </DropdownMenu.Trigger>
            <DropdownMenu.Portal>
              <DropdownMenu.Content align="end" sideOffset={4} class="z-50 min-w-52 border border-line bg-surface p-1">
                <DropdownMenu.Item class="flex h-8 cursor-pointer items-center gap-2 px-2 text-sm outline-none data-highlighted:bg-hover" onSelect={() => (pwdUser = u)}><KeyRound class="size-4" />{t('users.reset_password')}</DropdownMenu.Item>
                <DropdownMenu.Item class="flex h-8 cursor-pointer items-center gap-2 px-2 text-sm outline-none data-highlighted:bg-hover" onSelect={() => revokeAll(u)}><LogOut class="size-4" />{t('users.revoke_all')}</DropdownMenu.Item>
                <DropdownMenu.Separator class="my-1 h-px bg-line" />
                <DropdownMenu.Item class="flex h-8 cursor-pointer items-center gap-2 px-2 text-sm outline-none data-highlighted:bg-hover {u.enabled ? 'text-critical-ink' : ''}" onSelect={() => toggleUser(u)}>
                  {#if u.enabled}<UserX class="size-4" />{t('users.disable')}{:else}<UserCheck class="size-4" />{t('users.enable')}{/if}
                </DropdownMenu.Item>
              </DropdownMenu.Content>
            </DropdownMenu.Portal>
          </DropdownMenu.Root>
          <a href={href(`/users/${encodeURIComponent(u.id)}`)} class="hidden text-ink-3 hover:text-ink sm:block" aria-label={t('users.open', { name: u.username })}><ChevronRight class="size-4" /></a>
        </li>
      {/each}
    </ul>
  {/if}
{/if}

<Modal open={creating} onclose={() => (creating = false)} title={t('users.create')}>
  <form id="create-user" class="space-y-4" onsubmit={create}>
    <div><label class="label" for="username">{t('users.username')}</label><input id="username" class="field" autocomplete="off" required maxlength="255" value={form.username} oninput={(e) => onUsername(e.currentTarget.value)} /></div>
    <div><label class="label" for="password">{t('users.password')}</label><input id="password" class="field" type="password" autocomplete="new-password" required minlength="8" bind:value={form.password} /></div>
    <div>
      <label class="label" for="syn_id">{t('users.synthetic')}</label>
      <input id="syn_id" class="field font-mono" required maxlength="80" value={form.synthetic} oninput={(e) => { syntheticTouched = true; form.synthetic = e.currentTarget.value; }} />
      <p class="hint">{t('users.synthetic_hint')}</p>
    </div>
    {#if createError}<p class="border-l-2 border-critical py-0.5 pl-3 text-[13px] text-critical-ink" role="alert">{createError}</p>{/if}
  </form>
  {#snippet footer()}
    <Button onclick={() => (creating = false)}>{t('common.cancel')}</Button>
    <Button variant="primary" type="submit" form="create-user" loading={busy}>{t('users.create_submit')}</Button>
  {/snippet}
</Modal>

<PasswordModal user={pwdUser} onclose={() => (pwdUser = null)} />
