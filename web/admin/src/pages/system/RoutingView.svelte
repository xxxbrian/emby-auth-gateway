<script lang="ts">
  import { createQuery } from '@tanstack/svelte-query';
  import { Plus, Pencil, Trash2, Star, Radar } from '../../lib/icons';
  import Card from '../../lib/components/ui/Card.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import Badge from '../../lib/components/ui/Badge.svelte';
  import Modal from '../../lib/components/ui/Modal.svelte';
  import EmptyState from '../../lib/components/ui/EmptyState.svelte';
  import ErrorState from '../../lib/components/ui/ErrorState.svelte';
  import { api } from '../../lib/api/client.svelte';
  import { queryClient } from '../../lib/api/queries';
  import type { Endpoint, RouteRule } from '../../lib/api/types';
  import { relative } from '../../lib/format';
  import { confirmAction, errorText, toast } from '../../lib/ui.svelte';
  import { t } from '../../lib/i18n/index.svelte';

  const endpoints = createQuery(() => ({ queryKey: ['endpoints'], queryFn: ({ signal }) => api<{ items: Endpoint[] }>('/upstream/endpoints', { signal }) }));
  const rules = createQuery(() => ({ queryKey: ['route-rules'], queryFn: ({ signal }) => api<{ items: RouteRule[] }>('/route-rules', { signal }) }));
  let eps = $derived(endpoints.data?.items ?? []);
  let defaultKey = $derived(eps.find((e) => e.is_default)?.key ?? '');

  function refresh() {
    void queryClient.invalidateQueries({ queryKey: ['endpoints'] });
    void queryClient.invalidateQueries({ queryKey: ['route-rules'] });
    void queryClient.invalidateQueries({ queryKey: ['upstream'] });
  }

  // Endpoint editor
  let epOpen = $state(false);
  let epEditing = $state<Endpoint | null>(null);
  let ep = $state({ key: '', base_url: '', enabled: true, is_default: false });
  let epError = $state('');
  let epBusy = $state(false);
  function editEndpoint(e: Endpoint | null) {
    epEditing = e;
    ep = e ? { key: e.key, base_url: e.base_url, enabled: e.enabled, is_default: e.is_default } : { key: '', base_url: '', enabled: true, is_default: false };
    epError = '';
    epOpen = true;
  }
  async function saveEndpoint(e: SubmitEvent) {
    e.preventDefault();
    epBusy = true;
    epError = '';
    try {
      const body = { key: ep.key.trim(), base_url: ep.base_url.trim(), enabled: ep.enabled, is_default: ep.is_default, ...(epEditing ? { updated: epEditing.updated } : {}) };
      if (epEditing) await api(`/upstream/endpoints/${encodeURIComponent(epEditing.id)}`, { method: 'PUT', body });
      else await api('/upstream/endpoints', { method: 'POST', body });
      toast('success', t('routing.endpoint_saved'));
      epOpen = false;
      refresh();
    } catch (err) {
      epError = errorText(err);
    } finally {
      epBusy = false;
    }
  }
  async function makeDefault(e: Endpoint) {
    try {
      await api(`/upstream/endpoints/${encodeURIComponent(e.id)}`, { method: 'PUT', body: { key: e.key, base_url: e.base_url, enabled: true, is_default: true, updated: e.updated } });
      toast('success', t('routing.default_set', { key: e.key }));
    } catch (err) {
      toast('error', t('common.action_failed'), errorText(err));
    }
    refresh();
  }
  async function deleteEndpoint(e: Endpoint) {
    if (!(await confirmAction({ title: t('routing.delete_endpoint', { key: e.key }), body: t('routing.delete_endpoint_body'), confirmLabel: t('common.delete'), danger: true }))) return;
    try {
      await api(`/upstream/endpoints/${encodeURIComponent(e.id)}`, { method: 'DELETE' });
      toast('success', t('routing.endpoint_deleted'));
    } catch (err) {
      toast('error', t('common.action_failed'), errorText(err));
    }
    refresh();
  }
  let probingWs = $state<string | null>(null);
  async function probeWs(e: Endpoint) {
    probingWs = e.id;
    try {
      const res = await api<{ websocket_capable: boolean; error?: string }>(`/upstream/endpoints/${encodeURIComponent(e.id)}/probe-ws`, { method: 'POST' });
      if (res.websocket_capable) toast('success', t('routing.ws_ok', { key: e.key }));
      else toast('error', t('routing.ws_failed', { key: e.key }), res.error);
    } catch (err) {
      toast('error', t('common.action_failed'), errorText(err));
    } finally {
      probingWs = null;
      refresh();
    }
  }

  // Route rule editor
  let ruleOpen = $state(false);
  let ruleEditing = $state<RouteRule | null>(null);
  let rule = $state({ method: '', path: '', transport: '', target: '', priority: 100, enabled: true, reason: '' });
  let ruleError = $state('');
  let ruleBusy = $state(false);
  function editRule(r: RouteRule | null) {
    ruleEditing = r;
    rule = r ? { method: r.method ?? '', path: r.path, transport: r.transport ?? '', target: r.target, priority: r.priority, enabled: r.enabled, reason: r.reason ?? '' } : { method: '', path: '', transport: '', target: defaultKey, priority: 100, enabled: true, reason: '' };
    ruleError = '';
    ruleOpen = true;
  }
  async function saveRule(e: SubmitEvent) {
    e.preventDefault();
    ruleBusy = true;
    ruleError = '';
    try {
      const body = { ...rule, path: rule.path.trim(), reason: rule.reason.trim(), priority: Number(rule.priority), ...(ruleEditing ? { updated: ruleEditing.updated } : {}) };
      if (ruleEditing) await api(`/route-rules/${encodeURIComponent(ruleEditing.id)}`, { method: 'PUT', body });
      else await api('/route-rules', { method: 'POST', body });
      toast('success', t('routing.rule_saved'));
      ruleOpen = false;
      refresh();
    } catch (err) {
      ruleError = errorText(err);
    } finally {
      ruleBusy = false;
    }
  }
  async function deleteRule(r: RouteRule) {
    if (!(await confirmAction({ title: t('routing.delete_rule'), body: `${r.method || '*'} ${r.path} → ${r.target}`, confirmLabel: t('common.delete'), danger: true }))) return;
    try {
      await api(`/route-rules/${encodeURIComponent(r.id)}`, { method: 'DELETE' });
      toast('success', t('routing.rule_deleted'));
    } catch (err) {
      toast('error', t('common.action_failed'), errorText(err));
    }
    refresh();
  }

  // Preview
  let pv = $state({ method: 'GET', path: '', transport: '' });
  let pvResult = $state<{ target: string; reason?: string } | null>(null);
  async function preview(e: SubmitEvent) {
    e.preventDefault();
    try {
      pvResult = await api<{ target: string; reason?: string }>('/route-rules/preview', { query: pv });
    } catch (err) {
      pvResult = { target: '', reason: errorText(err) };
    }
  }
</script>

<Card title={t('routing.endpoints')} padded={false} class="mb-4">
  {#snippet actions()}<Button size="sm" onclick={() => editEndpoint(null)}>{#snippet icon()}<Plus class="size-3.5" />{/snippet}{t('routing.add_endpoint')}</Button>{/snippet}
  {#if endpoints.error && !endpoints.data}
    <div class="p-4"><ErrorState error={endpoints.error} onretry={() => endpoints.refetch()} /></div>
  {:else if !eps.length}
    <EmptyState title={t('routing.no_endpoints')} compact />
  {:else}
    <ul class="divide-y divide-line">
      {#each eps as e (e.id)}
        <li class="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3 sm:px-5">
          <div class="min-w-0 flex-1 basis-60">
            <p class="flex items-center gap-2 text-sm font-medium">{e.key}
              {#if e.is_default}<Badge tone="accent">{t('routing.default')}</Badge>{/if}
              {#if !e.enabled}<Badge>{t('routing.disabled')}</Badge>{/if}
            </p>
            <p class="truncate font-mono text-xs text-ink-3">{e.base_url}</p>
          </div>
          <div class="text-xs">
            {#if e.websocket_capable}<Badge tone="good">{t('routing.ws_capable')}</Badge>
            {:else if e.websocket_probed_at}<Badge tone="warning" class="max-w-56 truncate">{e.websocket_probe_error || t('routing.ws_not_capable')}</Badge>
            {:else}<Badge>{t('routing.ws_unknown')}</Badge>{/if}
            {#if e.websocket_probed_at}<span class="ml-1 text-ink-3">{relative(e.websocket_probed_at)}</span>{/if}
          </div>
          <div class="flex gap-1">
            <Button size="icon-sm" variant="ghost" loading={probingWs === e.id} aria-label={t('routing.probe_ws', { key: e.key })} title={t('routing.probe_ws', { key: e.key })} onclick={() => probeWs(e)}>{#snippet icon()}<Radar class="size-3.5" />{/snippet}</Button>
            {#if !e.is_default}<Button size="icon-sm" variant="ghost" aria-label={t('routing.make_default', { key: e.key })} title={t('routing.make_default', { key: e.key })} onclick={() => makeDefault(e)}>{#snippet icon()}<Star class="size-3.5" />{/snippet}</Button>{/if}
            <Button size="icon-sm" variant="ghost" aria-label={t('common.edit')} onclick={() => editEndpoint(e)}>{#snippet icon()}<Pencil class="size-3.5" />{/snippet}</Button>
            {#if !e.is_default}<Button size="icon-sm" variant="danger-ghost" aria-label={t('common.delete')} onclick={() => deleteEndpoint(e)}>{#snippet icon()}<Trash2 class="size-3.5" />{/snippet}</Button>{/if}
          </div>
        </li>
      {/each}
    </ul>
  {/if}
</Card>

<Card title={t('routing.rules')} padded={false}>
  {#snippet actions()}<Button size="sm" onclick={() => editRule(null)}>{#snippet icon()}<Plus class="size-3.5" />{/snippet}{t('routing.add_rule')}</Button>{/snippet}
  <form class="flex flex-wrap items-end gap-2 border-b border-line px-4 py-3 sm:px-5" onsubmit={preview}>
    <div class="w-24"><label class="label text-xs" for="pv-method">{t('policies.method')}</label><select id="pv-method" class="field h-8 text-sm" bind:value={pv.method}>{#each ['GET', 'POST', 'PUT', 'DELETE', ''] as m (m)}<option value={m}>{m || t('policies.any')}</option>{/each}</select></div>
    <div class="w-32"><label class="label text-xs" for="pv-transport">{t('routing.transport')}</label><select id="pv-transport" class="field h-8 text-sm" bind:value={pv.transport}><option value="">{t('routing.transport.any')}</option><option value="http">HTTP</option><option value="websocket">WebSocket</option></select></div>
    <div class="min-w-48 flex-1"><label class="label text-xs" for="pv-path">{t('routing.test_path')}</label><input id="pv-path" class="field h-8 font-mono text-sm" placeholder="/Videos/123/stream" required bind:value={pv.path} /></div>
    <Button size="sm" type="submit">{t('routing.test')}</Button>
    {#if pvResult}<p class="w-full text-sm" role="status">{pvResult.target ? t('routing.result', { target: pvResult.target }) : ''} <span class="text-ink-3">{pvResult.reason ?? ''}</span></p>{/if}
  </form>
  {#if rules.error && !rules.data}
    <div class="p-4"><ErrorState error={rules.error} onretry={() => rules.refetch()} /></div>
  {:else if !rules.data?.items.length}
    <EmptyState title={t('routing.no_rules')} compact />
  {:else}
    <div class="scroll-x">
      <table class="w-full min-w-[640px] text-sm">
        <thead class="border-b border-line text-left text-xs text-ink-3">
          <tr><th class="px-4 py-2 font-medium sm:px-5">{t('policies.priority')}</th><th class="px-3 py-2 font-medium">{t('policies.method')}</th><th class="px-3 py-2 font-medium">{t('policies.path')}</th><th class="px-3 py-2 font-medium">{t('routing.transport')}</th><th class="px-3 py-2 font-medium">{t('routing.target')}</th><th class="px-3 py-2"></th></tr>
        </thead>
        <tbody class="divide-y divide-line">
          {#each rules.data.items as r (r.id)}
            <tr class={r.enabled ? '' : 'opacity-50'}>
              <td class="num px-4 py-2 sm:px-5">{r.priority}</td>
              <td class="px-3 py-2 font-mono text-xs">{r.method || '*'}</td>
              <td class="px-3 py-2 font-mono text-xs">{r.path}{#if r.reason}<span class="block font-sans text-ink-3">{r.reason}</span>{/if}</td>
              <td class="px-3 py-2 text-xs">{r.transport || t('routing.transport.any')}</td>
              <td class="px-3 py-2 text-xs">{r.target}</td>
              <td class="px-3 py-2 text-right whitespace-nowrap">
                <Button size="icon-sm" variant="ghost" aria-label={t('common.edit')} onclick={() => editRule(r)}>{#snippet icon()}<Pencil class="size-3.5" />{/snippet}</Button>
                <Button size="icon-sm" variant="danger-ghost" aria-label={t('common.delete')} onclick={() => deleteRule(r)}>{#snippet icon()}<Trash2 class="size-3.5" />{/snippet}</Button>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {/if}
</Card>

<Modal open={epOpen} onclose={() => (epOpen = false)} title={epEditing ? t('routing.edit_endpoint') : t('routing.add_endpoint')}>
  <form id="ep-form" class="space-y-4" onsubmit={saveEndpoint}>
    <div><label class="label" for="ep_key">{t('routing.key')}</label><input id="ep_key" class="field" required maxlength="80" bind:value={ep.key} /></div>
    <div><label class="label" for="ep_url">{t('upstream.address')}</label><input id="ep_url" class="field font-mono" type="url" required bind:value={ep.base_url} /></div>
    <label class="flex items-center gap-2 text-sm"><input type="checkbox" bind:checked={ep.enabled} />{t('routing.enabled')}</label>
    <label class="flex items-center gap-2 text-sm"><input type="checkbox" bind:checked={ep.is_default} />{t('routing.is_default')}</label>
    {#if epError}<p class="border-l-2 border-critical py-0.5 pl-3 text-[13px] text-critical-ink" role="alert">{epError}</p>{/if}
  </form>
  {#snippet footer()}<Button onclick={() => (epOpen = false)}>{t('common.cancel')}</Button><Button variant="primary" type="submit" form="ep-form" loading={epBusy}>{t('common.save')}</Button>{/snippet}
</Modal>

<Modal open={ruleOpen} onclose={() => (ruleOpen = false)} title={ruleEditing ? t('routing.edit_rule') : t('routing.add_rule')}>
  <form id="rule-form" class="grid gap-4 sm:grid-cols-2" onsubmit={saveRule}>
    <div class="sm:col-span-2"><label class="label" for="rr_path">{t('policies.path')}</label><input id="rr_path" class="field font-mono" required maxlength="512" placeholder="/Videos/*" bind:value={rule.path} /></div>
    <div><label class="label" for="rr_method">{t('policies.method')}</label><select id="rr_method" class="field" bind:value={rule.method}>{#each ['', 'GET', 'POST', 'PUT', 'DELETE'] as m (m)}<option value={m}>{m || t('policies.any')}</option>{/each}</select></div>
    <div><label class="label" for="rr_transport">{t('routing.transport')}</label><select id="rr_transport" class="field" bind:value={rule.transport}><option value="">{t('routing.transport.any')}</option><option value="http">HTTP</option><option value="websocket">WebSocket</option></select></div>
    <div><label class="label" for="rr_target">{t('routing.target')}</label><select id="rr_target" class="field" required bind:value={rule.target}>{#each eps.filter((e) => e.enabled || e.key === rule.target) as e (e.id)}<option value={e.key}>{e.key}{e.enabled ? '' : ` (${t('routing.disabled')})`}</option>{/each}</select></div>
    <div><label class="label" for="rr_priority">{t('policies.priority')}</label><input id="rr_priority" class="field num" type="number" bind:value={rule.priority} /></div>
    <div class="sm:col-span-2"><label class="label" for="rr_reason">{t('policies.reason')}</label><input id="rr_reason" class="field" maxlength="255" bind:value={rule.reason} /></div>
    <label class="flex items-center gap-2 text-sm sm:col-span-2"><input type="checkbox" bind:checked={rule.enabled} />{t('routing.enabled')}</label>
    {#if ruleError}<p class="border-l-2 border-critical py-0.5 pl-3 text-[13px] text-critical-ink sm:col-span-2" role="alert">{ruleError}</p>{/if}
  </form>
  {#snippet footer()}<Button onclick={() => (ruleOpen = false)}>{t('common.cancel')}</Button><Button variant="primary" type="submit" form="rule-form" loading={ruleBusy}>{t('common.save')}</Button>{/snippet}
</Modal>
