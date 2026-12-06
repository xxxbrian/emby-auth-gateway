<script lang="ts">
  import Notice from '../../lib/components/ui/Notice.svelte';
  // Upstream Emby connection: current state, and a probe → confirm → apply
  // flow for changing the address or the shared backend account.
  import { createQuery } from '@tanstack/svelte-query';
  import { CircleCheck, TriangleAlert } from '../../lib/icons';
  import Card from '../../lib/components/ui/Card.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import Badge from '../../lib/components/ui/Badge.svelte';
  import KeyValue from '../../lib/components/ui/KeyValue.svelte';
  import QueryState from '../../lib/components/ui/QueryState.svelte';
  import ReauthModal from './ReauthModal.svelte';
  import { api, ApiError, sessionTag } from '../../lib/api/client.svelte';
  import { queryClient } from '../../lib/api/queries';
  import type { ProbeResult, Upstream } from '../../lib/api/types';
  import { dateTime, ms, relative } from '../../lib/format';
  import { errorText, toast } from '../../lib/ui.svelte';
  import { t } from '../../lib/i18n/index.svelte';
  import { live } from '../../lib/live.svelte';

  const upstream = createQuery(() => ({ queryKey: ['upstream'], queryFn: ({ signal }) => api<Upstream>('/upstream', { signal }) }));
  let u = $derived(upstream.data);

  interface UpstreamForm {
    emby_base_url: string;
    backend_username: string;
    backend_password: string;
    backend_user_agent: string;
    backend_authorization_client: string;
    backend_authorization_device: string;
    backend_authorization_version: string;
  }

  function formFromUpstream(src: Upstream): UpstreamForm {
    return {
      emby_base_url: src.base_url ?? '',
      backend_username: src.backend_username ?? '',
      backend_password: '',
      backend_user_agent: src.backend_user_agent ?? '',
      backend_authorization_client: src.backend_authorization_client ?? '',
      backend_authorization_device: src.backend_authorization_device ?? '',
      backend_authorization_version: src.backend_authorization_version ?? '',
    };
  }

  // Configuration revision excludes volatile auth rotation fields like token_updated_at.
  function configRevision(src: Upstream): string {
    return JSON.stringify(formFromUpstream(src));
  }

  let form = $state<UpstreamForm>({ emby_base_url: '', backend_username: '', backend_password: '', backend_user_agent: '', backend_authorization_client: '', backend_authorization_device: '', backend_authorization_version: '' });
  let baseline = $state<string | null>(null);
  let formKey = $derived(JSON.stringify(form));
  let dirty = $derived(baseline !== null && formKey !== baseline);

  function syncForm(src: Upstream) {
    const next = formFromUpstream(src);
    form = next;
    baseline = JSON.stringify(next);
  }

  $effect(() => {
    if (!u) return;
    const rev = configRevision(u);
    if (baseline === null || (!dirty && baseline !== rev)) {
      syncForm(u);
    }
  });

  let probing = $state(false);
  // The probed draft is captured whole: the apply must send exactly what the
  // admin reviewed, even if a refetch resyncs a clean form meanwhile.
  let probe = $state<{ result?: ProbeResult; error?: string; key: string; draft: UpstreamForm } | null>(null);
  let probeValid = $derived(!!probe?.result && probe.key === formKey);
  let confirming = $state(false);
  let force = $state(false);
  let activeMedia = $derived((live.frame?.playbacks.length ?? 0) + (live.frame?.transfers.length ?? 0));

  function resetEdits() {
    if (!u) return;
    syncForm(u);
    probe = null;
  }

  async function runProbe(e: SubmitEvent) {
    e.preventDefault();
    probing = true;
    const key = formKey;
    const draft = { ...form };
    // Session-owned: a probe answer from the retired session must not become
    // the basis of a confirmation under the new one.
    const tag = sessionTag();
    try {
      const result = await api<ProbeResult>('/upstream/probe', { method: 'POST', body: { ...draft, force: false } });
      if (sessionTag() !== tag) return;
      probe = { result, key, draft };
    } catch (err) {
      if (sessionTag() !== tag) return;
      probe = { error: errorText(err), key, draft };
    } finally {
      probing = false;
    }
  }

  async function apply(ticket: string) {
    const draft = probe?.draft;
    if (!draft) throw new Error(t('upstream.probe_first'));
    // Session-owned: a success that lands after the session ended must not
    // repopulate the new session's cache or form.
    const tag = sessionTag();
    try {
      const res = await api<{ cleanup_warning: string; audit_warning?: string; upstream: Upstream }>('/upstream/reconfigure', { method: 'POST', body: { ...draft, force }, reauth: ticket });
      if (sessionTag() !== tag) {
        // The session that will consume this answer is gone; release the
        // modal without adopting any of the retired session's state.
        confirming = false;
        probe = null;
        return;
      }
      confirming = false;
      probe = null;
      if (res.upstream) {
        queryClient.setQueryData(['upstream'], res.upstream);
        // The submitted draft is now the server's configuration. Fields the
        // admin has not edited since submitting resync to it; newer edits
        // made while the apply was pending stay in the form.
        const nextBaseline = JSON.stringify(formFromUpstream(res.upstream));
        const submitted = JSON.stringify(draft);
        if (formKey === submitted) {
          syncForm(res.upstream);
        } else {
          if (form.backend_password === draft.backend_password) form.backend_password = '';
          baseline = nextBaseline;
        }
      } else {
        baseline = null;
      }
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
  <QueryState query={upstream} />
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
        {#if u.last_login_error}<Notice tone="critical" size="sm" class="mb-4 break-words">{u.last_login_error}</Notice>{/if}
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
            <Notice tone="good" size="sm" role="status">
              <p class="flex items-center gap-2 font-medium text-good-ink"><CircleCheck class="size-4" />{t('upstream.probe_ok', { latency: ms(probe.result.latency_ms) })}</p>
              <p class="mt-1 text-ink-2">{probe.result.server_name} · {probe.result.server_version}</p>
            </Notice>
          {:else}
            <Notice tone="critical" size="sm" bare>
              <p class="flex items-center gap-2 font-medium text-critical-ink"><TriangleAlert class="size-4" />{t('upstream.probe_failed')}</p>
              <p class="mt-1 break-words text-ink-2">{probe.error}</p>
            </Notice>
          {/if}
        {/if}

        <div class="flex flex-wrap justify-end gap-2">
          {#if dirty}
            <Button variant="ghost" onclick={resetEdits}>{t('upstream.reset')}</Button>
          {/if}
          <Button type="submit" loading={probing}>{t('upstream.probe')}</Button>
          <Button variant="danger" disabled={!probeValid} onclick={() => { force = false; confirming = true; }}>{t('upstream.apply')}</Button>
        </div>
      </form>
    </Card>
  </div>
{/if}

<ReauthModal open={confirming} onclose={() => (confirming = false)} onticket={apply} title={t('upstream.confirm_title')} description={t('upstream.confirm_body')}>
  {#snippet extra()}
    {#if activeMedia > 0}
      <Notice tone="warning" size="sm">{t('upstream.active_now', { n: activeMedia })}</Notice>
    {/if}
    <label class="flex items-start gap-2 text-sm">
      <input type="checkbox" class="mt-1" bind:checked={force} />
      <span>{t('upstream.force')}<span class="block text-xs text-ink-3">{t('upstream.force_help')}</span></span>
    </label>
  {/snippet}
</ReauthModal>
