<script lang="ts">
  import { createQuery } from '@tanstack/svelte-query';
  import { Plus, Pencil, Trash2, ShieldPlus } from '../../lib/icons';
  import Card from '../../lib/components/ui/Card.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import Badge from '../../lib/components/ui/Badge.svelte';
  import Modal from '../../lib/components/ui/Modal.svelte';
  import EmptyState from '../../lib/components/ui/EmptyState.svelte';
  import ErrorState from '../../lib/components/ui/ErrorState.svelte';
  import { api } from '../../lib/api/client.svelte';
  import { queryClient } from '../../lib/api/queries';
  import type { PathPolicy, PolicyDecision } from '../../lib/api/types';
  import { confirmAction, errorText, toast } from '../../lib/ui.svelte';
  import { t } from '../../lib/i18n/index.svelte';

  const policies = createQuery(() => ({ queryKey: ['policies'], queryFn: ({ signal }) => api<{ items: PathPolicy[] }>('/path-policies', { signal }) }));
  const refresh = () => queryClient.invalidateQueries({ queryKey: ['policies'] });

  let open = $state(false);
  let editing = $state<PathPolicy | null>(null);
  let f = $state({ method: '*', path: '', action: 'deny', reason: '', priority: 100, enabled: true });
  let error = $state('');
  let busy = $state(false);
  function edit(p: PathPolicy | null) {
    editing = p;
    f = p ? { method: p.method || '*', path: p.path, action: p.action, reason: p.reason, priority: p.priority, enabled: p.enabled } : { method: '*', path: '', action: 'deny', reason: '', priority: 100, enabled: true };
    error = '';
    open = true;
  }
  async function save(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    error = '';
    try {
      const body = { method: f.method === '*' ? '' : f.method, path: f.path.trim(), action: f.action, reason: f.reason.trim(), priority: Number(f.priority), enabled: f.enabled, ...(editing ? { updated: editing.updated } : {}) };
      if (editing) await api(`/path-policies/${encodeURIComponent(editing.id)}`, { method: 'PUT', body });
      else await api('/path-policies', { method: 'POST', body });
      toast('success', t('policies.saved'));
      open = false;
      void refresh();
    } catch (err) {
      error = errorText(err);
    } finally {
      busy = false;
    }
  }
  async function remove(p: PathPolicy) {
    if (!(await confirmAction({ title: t('policies.delete_title'), body: `${p.method || '*'} ${p.path}`, confirmLabel: t('common.delete'), danger: true }))) return;
    try {
      await api(`/path-policies/${encodeURIComponent(p.id)}`, { method: 'DELETE' });
      toast('success', t('policies.deleted'));
    } catch (err) {
      toast('error', t('common.action_failed'), errorText(err));
    }
    void refresh();
  }
  async function installDefaults() {
    if (!(await confirmAction({ title: t('policies.defaults_title'), body: t('policies.defaults_body'), confirmLabel: t('policies.defaults') }))) return;
    try {
      const res = await api<{ created: number; preserved: number }>('/path-policies/install-defaults', { method: 'POST' });
      toast('success', t('policies.defaults_done', { created: res.created, preserved: res.preserved }));
    } catch (err) {
      toast('error', t('common.action_failed'), errorText(err));
    }
    void refresh();
  }

  let pv = $state({ method: 'GET', path: '' });
  let decision = $state<PolicyDecision | { error: string } | null>(null);
  async function preview(e: SubmitEvent) {
    e.preventDefault();
    try {
      decision = await api<PolicyDecision>('/path-policies/preview', { query: pv });
    } catch (err) {
      decision = { error: errorText(err) };
    }
  }
</script>

<Card title={t('policies.title')} padded={false}>
  {#snippet actions()}
    <Button size="sm" variant="ghost" onclick={installDefaults}>{#snippet icon()}<ShieldPlus class="size-3.5" />{/snippet}{t('policies.defaults')}</Button>
    <Button size="sm" onclick={() => edit(null)}>{#snippet icon()}<Plus class="size-3.5" />{/snippet}{t('policies.add')}</Button>
  {/snippet}
  <form class="flex flex-wrap items-end gap-2 border-b border-line px-4 py-3 sm:px-5" onsubmit={preview}>
    <div class="w-24"><label class="label text-xs" for="preview_method">{t('policies.method')}</label><select id="preview_method" class="field h-8 text-sm" bind:value={pv.method}>{#each ['GET', 'POST', 'PUT', 'DELETE', '*'] as m (m)}<option value={m}>{m}</option>{/each}</select></div>
    <div class="min-w-48 flex-1"><label class="label text-xs" for="preview_path">{t('routing.test_path')}</label><input id="preview_path" class="field h-8 font-mono text-sm" placeholder="/System/Configuration" required bind:value={pv.path} /></div>
    <Button size="sm" type="submit">{t('routing.test')}</Button>
    {#if decision}
      <p class="w-full text-sm" role="status">
        {#if 'error' in decision}<span class="text-critical-ink">{decision.error}</span>
        {:else}<Badge tone={decision.allowed ? 'good' : 'critical'}>{decision.allowed ? t('policies.allowed') : t('policies.denied')}</Badge> <span class="text-ink-2">{decision.reason || (decision.policy_id ? '' : t('policies.no_match'))}</span>{/if}
      </p>
    {/if}
  </form>
  {#if policies.error && !policies.data}
    <div class="p-4"><ErrorState error={policies.error} onretry={() => policies.refetch()} /></div>
  {:else if !policies.data?.items.length}
    <EmptyState title={t('policies.none')} compact />
  {:else}
    <div class="scroll-x">
      <table class="w-full min-w-[640px] text-sm">
        <thead class="border-b border-line text-left text-xs text-ink-3">
          <tr><th class="px-4 py-2 font-medium sm:px-5">{t('policies.priority')}</th><th class="px-3 py-2 font-medium">{t('policies.method')}</th><th class="px-3 py-2 font-medium">{t('policies.path')}</th><th class="px-3 py-2 font-medium">{t('policies.action')}</th><th class="px-3 py-2 font-medium">{t('policies.reason')}</th><th class="px-3 py-2"></th></tr>
        </thead>
        <tbody class="divide-y divide-line">
          {#each policies.data.items as p (p.id)}
            <tr class={p.enabled ? '' : 'opacity-50'}>
              <td class="num px-4 py-2 sm:px-5">{p.priority}</td>
              <td class="px-3 py-2 font-mono text-xs">{p.method || '*'}</td>
              <td class="px-3 py-2 font-mono text-xs">{p.path}</td>
              <td class="px-3 py-2"><Badge tone={p.action === 'deny' ? 'critical' : 'good'}>{p.action === 'deny' ? t('policies.deny') : t('policies.allow')}</Badge></td>
              <td class="max-w-64 truncate px-3 py-2 text-xs text-ink-2" title={p.reason}>{p.reason}</td>
              <td class="px-3 py-2 text-right whitespace-nowrap">
                <Button size="icon-sm" variant="ghost" aria-label={t('common.edit')} onclick={() => edit(p)}>{#snippet icon()}<Pencil class="size-3.5" />{/snippet}</Button>
                <Button size="icon-sm" variant="danger-ghost" aria-label={t('common.delete')} onclick={() => remove(p)}>{#snippet icon()}<Trash2 class="size-3.5" />{/snippet}</Button>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {/if}
</Card>

<Modal open={open} onclose={() => (open = false)} title={editing ? t('policies.edit') : t('policies.add')}>
  <form id="policy-form" class="grid gap-4 sm:grid-cols-2" onsubmit={save}>
    <div class="sm:col-span-2"><label class="label" for="p_path">{t('policies.path')}</label><input id="p_path" class="field font-mono" required maxlength="512" bind:value={f.path} /></div>
    <div><label class="label" for="p_method">{t('policies.method')}</label><select id="p_method" class="field" bind:value={f.method}>{#each ['*', 'GET', 'POST', 'PUT', 'DELETE'] as m (m)}<option value={m}>{m === '*' ? t('policies.any') : m}</option>{/each}</select></div>
    <div><label class="label" for="p_action">{t('policies.action')}</label><select id="p_action" class="field" bind:value={f.action}><option value="deny">{t('policies.deny')}</option><option value="allow">{t('policies.allow')}</option></select></div>
    <div><label class="label" for="p_priority">{t('policies.priority')}</label><input id="p_priority" class="field num" type="number" bind:value={f.priority} /></div>
    <div><label class="label" for="p_reason">{t('policies.reason')}</label><input id="p_reason" class="field" maxlength="255" bind:value={f.reason} /></div>
    <label class="flex items-center gap-2 text-sm sm:col-span-2"><input type="checkbox" bind:checked={f.enabled} />{t('routing.enabled')}</label>
    {#if error}<p class="border-l-2 border-critical py-0.5 pl-3 text-[13px] text-critical-ink sm:col-span-2" role="alert">{error}</p>{/if}
  </form>
  {#snippet footer()}<Button onclick={() => (open = false)}>{t('common.cancel')}</Button><Button variant="primary" type="submit" form="policy-form" loading={busy}>{t('common.save')}</Button>{/snippet}
</Modal>
