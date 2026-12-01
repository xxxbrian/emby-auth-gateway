<script lang="ts">
  // Upstream Emby connection: current state, and a probe → confirm → apply
  // flow for changing the address or the shared backend account.
  import { createQuery } from '@tanstack/svelte-query';
  import { CircleCheck, TriangleAlert } from '../../lib/icons';
  import Card from '../../lib/components/ui/Card.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import Badge from '../../lib/components/ui/Badge.svelte';
  import KeyValue from '../../lib/components/ui/KeyValue.svelte';
  import ErrorState from '../../lib/components/ui/ErrorState.svelte';
  import ReauthModal from './ReauthModal.svelte';
  import { api, ApiError } from '../../lib/api/client.svelte';
  import { queryClient } from '../../lib/api/queries';
  import type { ProbeResult, Upstream } from '../../lib/api/types';
  import { dateTime, ms, relative } from '../../lib/format';
  import { errorText, toast } from '../../lib/ui.svelte';
  import { t } from '../../lib/i18n/index.svelte';
  import { live } from '../../lib/live.svelte';

  const upstream = createQuery(() => ({ queryKey: ['upstream'], queryFn: ({ signal }) => api<Upstream>('/upstream', { signal }) }));
  let u = $derived(upstream.data);

  let form = $state({ emby_base_url: '', backend_username: '', backend_password: '', backend_user_agent: '', backend_authorization_client: '', backend_authorization_device: '', backend_authorization_version: '' });
  let loadedFrom = $state<string | null>(null);
  $effect(() => {
    if (!u || loadedFrom === u.token_updated_at + (u.base_url ?? '')) return;
    loadedFrom = u.token_updated_at + (u.base_url ?? '');
    form = {
      emby_base_url: u.base_url ?? '',
      backend_username: u.backend_username ?? '',
      backend_password: '',
      backend_user_agent: u.backend_user_agent ?? '',
      backend_authorization_client: u.backend_authorization_client ?? '',
      backend_authorization_device: u.backend_authorization_device ?? '',
      backend_authorization_version: u.backend_authorization_version ?? '',
    };
  });

  let probing = $state(false);
  let probe = $state<{ result?: ProbeResult; error?: string; key: string } | null>(null);
  let formKey = $derived(JSON.stringify(form));
  let probeValid = $derived(!!probe?.result && probe.key === formKey);
  let confirming = $state(false);
  let force = $state(false);
  let applyError = $state('');
  let activeMedia = $derived((live.frame?.playbacks.length ?? 0) + (live.frame?.transfers.length ?? 0));

  async function runProbe(e: SubmitEvent) {
    e.preventDefault();
    probing = true;
    const key = formKey;
    try {
      const result = await api<ProbeResult>('/upstream/probe', { method: 'POST', body: { ...form, force: false } });
      probe = { result, key };
    } catch (err) {
      probe = { error: errorText(err), key };
    } finally {
      probing = false;
    }
  }

  async function apply(ticket: string) {
    applyError = '';
    try {
      const res = await api<{ cleanup_warning: string; audit_warning?: string; upstream: Upstream }>('/upstream/reconfigure', { method: 'POST', body: { ...form, force }, reauth: ticket });
      confirming = false;
      probe = null;
      toast('success', t('upstream.applied'), [res.cleanup_warning, res.audit_warning].filter(Boolean).join(' '));
      void queryClient.invalidateQueries({ queryKey: ['upstream'] });
      void queryClient.invalidateQueries({ queryKey: ['endpoints'] });
    } catch (err) {
      if (err instanceof ApiError && err.code === 'active_media_load') throw new Error(t('upstream.active_media'));
      throw err;
    }
  }
</script>

{#if upstream.error && !u}
  <ErrorState error={upstream.error} onretry={() => upstream.refetch()} />
{:else}
  <div class="grid gap-4 lg:grid-cols-5">
    <Card title={t('upstream.status')} class="lg:col-span-2">
      {#if !u}
        <div class="h-40 animate-pulse bg-surface-2"></div>
      {:else if !u.configured}
        <p class="text-sm text-ink-2">{t('upstream.not_configured')}</p>
      {:else}
        <div class="mb-4 flex items-center gap-2">
          {#if u.last_login_error}<Badge tone="critical" dot>{t('upstream.login_failing')}</Badge>{:else if u.token_set}<Badge tone="good" dot>{t('upstream.signed_in')}</Badge>{:else}<Badge tone="warning" dot>{t('upstream.no_token')}</Badge>{/if}
          {#if u.endpoint_active === false}<Badge tone="warning">{t('upstream.endpoint_disabled')}</Badge>{/if}
        </div>
        {#if u.last_login_error}<p class="mb-4 border-l-2 border-critical py-0.5 pl-3 text-[13px] break-words text-critical-ink">{u.last_login_error}</p>{/if}
        <KeyValue
          cols={1}
          items={[
            { label: t('upstream.server'), value: u.server_name ? `${u.server_name} · ${u.server_version ?? ''}` : '—' },
            { label: t('upstream.address'), value: u.base_url ?? '—', mono: true },
            { label: t('upstream.account'), value: u.backend_username ?? '—' },
            { label: t('upstream.last_login'), value: u.last_login_at ? `${dateTime(u.last_login_at)} · ${relative(u.last_login_at)}` : '—' },
            { label: t('upstream.server_id'), value: u.server_id ?? '—', mono: true },
            { label: t('upstream.version_checked'), value: u.version_checked_at ? relative(u.version_checked_at) : '—' },
          ]}
        />
      {/if}
    </Card>

    <Card title={t('upstream.change')} class="lg:col-span-3">
      <form class="space-y-4" onsubmit={runProbe}>
        <div class="grid gap-4 sm:grid-cols-2">
          <div class="sm:col-span-2"><label class="label" for="emby_base_url">{t('upstream.address')}</label><input id="emby_base_url" class="field font-mono" type="url" required placeholder="https://emby.example.com" bind:value={form.emby_base_url} /></div>
          <div><label class="label" for="backend_username">{t('upstream.account')}</label><input id="backend_username" class="field" required autocomplete="off" bind:value={form.backend_username} /></div>
          <div><label class="label" for="backend_password">{t('upstream.password')}</label><input id="backend_password" class="field" type="password" autocomplete="new-password" placeholder={u?.password_set ? t('upstream.password_keep') : ''} bind:value={form.backend_password} /></div>
        </div>
        <details class="border border-line">
          <summary class="cursor-pointer px-3 py-2 text-sm font-medium">{t('upstream.identity')}</summary>
          <div class="grid gap-4 border-t border-line p-3 sm:grid-cols-2">
            <div class="sm:col-span-2"><label class="label" for="backend_user_agent">User-Agent</label><input id="backend_user_agent" class="field font-mono text-xs" bind:value={form.backend_user_agent} /></div>
            <div><label class="label" for="backend_authorization_client">{t('upstream.client')}</label><input id="backend_authorization_client" class="field" bind:value={form.backend_authorization_client} /></div>
            <div><label class="label" for="backend_authorization_device">{t('upstream.device')}</label><input id="backend_authorization_device" class="field" bind:value={form.backend_authorization_device} /></div>
            <div><label class="label" for="backend_authorization_version">{t('upstream.version')}</label><input id="backend_authorization_version" class="field" bind:value={form.backend_authorization_version} /></div>
          </div>
        </details>

        {#if probe && probe.key === formKey}
          {#if probe.result}
            <div class="border-l-2 border-good py-0.5 pl-3 text-[13px]" role="status">
              <p class="flex items-center gap-2 font-medium text-good-ink"><CircleCheck class="size-4" />{t('upstream.probe_ok', { latency: ms(probe.result.latency_ms) })}</p>
              <p class="mt-1 text-ink-2">{probe.result.server_name} · {probe.result.server_version}</p>
            </div>
          {:else}
            <div class="border-l-2 border-critical py-0.5 pl-3 text-[13px]" role="alert">
              <p class="flex items-center gap-2 font-medium text-critical-ink"><TriangleAlert class="size-4" />{t('upstream.probe_failed')}</p>
              <p class="mt-1 break-words text-ink-2">{probe.error}</p>
            </div>
          {/if}
        {/if}

        <div class="flex flex-wrap justify-end gap-2">
          <Button type="submit" loading={probing}>{t('upstream.probe')}</Button>
          <Button variant="danger" disabled={!probeValid} onclick={() => { force = false; applyError = ''; confirming = true; }}>{t('upstream.apply')}</Button>
        </div>
        
      </form>
    </Card>
  </div>
{/if}

<ReauthModal open={confirming} onclose={() => (confirming = false)} onticket={apply} title={t('upstream.confirm_title')} description={t('upstream.confirm_body')}>
  {#snippet extra()}
    {#if activeMedia > 0}
      <p class="border-l-2 border-warning py-0.5 pl-3 text-[13px] text-warning-ink">{t('upstream.active_now', { n: activeMedia })}</p>
    {/if}
    <label class="flex items-start gap-2 text-sm">
      <input type="checkbox" class="mt-1" bind:checked={force} />
      <span>{t('upstream.force')}<span class="block text-xs text-ink-3">{t('upstream.force_help')}</span></span>
    </label>
    {#if applyError}<p class="text-sm text-critical-ink">{applyError}</p>{/if}
  {/snippet}
</ReauthModal>
