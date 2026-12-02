<script lang="ts">
  import Notice from '../../lib/components/ui/Notice.svelte';
  import { createQuery } from '@tanstack/svelte-query';
  import { Database, ExternalLink } from '../../lib/icons';
  import Card from '../../lib/components/ui/Card.svelte';
  import KeyValue from '../../lib/components/ui/KeyValue.svelte';
  import Badge from '../../lib/components/ui/Badge.svelte';
  import ErrorState from '../../lib/components/ui/ErrorState.svelte';
  import QueryState from '../../lib/components/ui/QueryState.svelte';
  import { api } from '../../lib/api/client.svelte';
  import type { HistoryStatus, SystemInfo } from '../../lib/api/types';
  import { bytes, dateTime, duration, num, relative } from '../../lib/format';
  import { t } from '../../lib/i18n/index.svelte';
  import { live } from '../../lib/live.svelte';

  const system = createQuery(() => ({ queryKey: ['system'], queryFn: ({ signal }) => api<SystemInfo>('/system', { signal }), refetchInterval: 30_000 }));
  const history = createQuery(() => ({ queryKey: ['history', 'status'], queryFn: ({ signal }) => api<HistoryStatus>('/history/status', { signal }), refetchInterval: 30_000 }));
  let ov = $derived(live.frame?.overview);
  const keep = (d: number) => (d > 0 ? t('about.days', { n: d }) : t('about.forever'));
</script>

<div class="grid gap-4 lg:grid-cols-2">
  <Card title={t('about.gateway')}>
    {#if system.error && !system.data}
      <QueryState query={system} />
    {:else if system.data}
      {@const s = system.data}
      <KeyValue
        items={[
          { label: t('about.version'), value: s.version },
          { label: t('about.go'), value: s.go_version },
          { label: t('about.started'), value: `${dateTime(s.started_at)} · ${t('about.up', { time: duration(s.uptime_sec) })}` },
          { label: t('about.boot'), value: s.boot_id, mono: true },
          { label: t('about.goroutines'), value: num(s.goroutines) },
          { label: t('about.heap'), value: bytes(s.heap_bytes) },
          { label: t('about.telemetry_drops'), value: num(ov?.reliability.telemetry_drops ?? 0) },
          { label: t('about.userdata_fails'), value: num(ov?.reliability.userdata_write_fail_5m ?? 0) },
        ]}
      />
    {:else}
      <div class="h-40 animate-pulse bg-surface-2"></div>
    {/if}
  </Card>

  <Card title={t('about.history')}>
    {#if history.data}
      {@const h = history.data}
      <div class="mb-4 flex items-center gap-2">
        {#if !h.running}<Badge tone="critical" dot>{t('about.recorder_stopped')}</Badge>
        {:else if h.last_error && h.last_error_at && Date.now() - Date.parse(h.last_error_at) < 3600_000}<Badge tone="warning" dot>{t('about.recorder_errors')}</Badge>
        {:else}<Badge tone="good" dot>{t('about.recorder_ok')}</Badge>{/if}
      </div>
      {#if h.last_error}<Notice tone="neutral" class="mb-4 font-mono text-xs break-words">{h.last_error} · {relative(h.last_error_at)}</Notice>{/if}
      <KeyValue
        items={[
          { label: t('about.last_minute'), value: h.last_minute ? relative(h.last_minute) : '—' },
          { label: t('about.maintenance'), value: h.last_maintenance_at ? relative(h.last_maintenance_at) : '—' },
          { label: t('about.keep_minute'), value: keep(h.retention.minute_days) },
          { label: t('about.keep_hour'), value: keep(h.retention.hour_days) },
          { label: t('about.keep_playback'), value: keep(h.retention.playback_days) },
          { label: t('about.keep_stream'), value: keep(h.retention.stream_days) },
          { label: t('about.write_errors'), value: num(h.write_errors) },
        ]}
      />
    {:else if history.error}
      <ErrorState error={history.error} />
    {:else}
      <div class="h-40 animate-pulse bg-surface-2"></div>
    {/if}
  </Card>

  <Card title={t('about.data')} class="lg:col-span-2">
    <div class="flex flex-wrap items-center justify-between gap-4">
      <a class="inline-flex h-9 items-center gap-2 border border-line-strong px-3.5 text-sm font-medium hover:bg-hover" href="/_/" target="_blank" rel="noopener">
        <Database class="size-4" />{t('nav.pocketbase')}<ExternalLink class="size-3.5 text-ink-3" />
      </a>
    </div>
  </Card>
</div>
