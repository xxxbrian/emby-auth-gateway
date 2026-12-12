<script lang="ts">
  import Notice from '../../lib/components/ui/Notice.svelte';
  // One live buffered stream (?stream=<boot>:<id>): the delivery pipeline
  // Emby → gateway buffer → client, which side is waiting, and raw state.
  import { createQuery } from '@tanstack/svelte-query';
  import { Server, Layers, MonitorPlay, ArrowRight } from '../../lib/icons';
  import Sheet from '../../lib/components/ui/Sheet.svelte';
  import KeyValue from '../../lib/components/ui/KeyValue.svelte';
  import Badge from '../../lib/components/ui/Badge.svelte';
  import Progress from '../../lib/components/ui/Progress.svelte';
  import StatusDot from '../../lib/components/ui/StatusDot.svelte';
  import MediaTitle from '../../lib/components/media/MediaTitle.svelte';
  import { selectedMedia } from '../../lib/media.svelte';
  import { api, ApiError } from '../../lib/api/client.svelte';
  import type { BufferStream } from '../../lib/api/types';
  import { bytes, ms, duration, dateTime, humanize } from '../../lib/format';
  import { t, tx } from '../../lib/i18n/index.svelte';
  import { router, setQuery, href } from '../../lib/router.svelte';
  import { fill, healthTone, streamState } from './buffer';

  let ref = $derived.by(() => {
    const raw = router.route.query.get('stream');
    if (!raw) return null;
    const i = raw.lastIndexOf(':');
    return i > 0 ? { boot: raw.slice(0, i), id: raw.slice(i + 1) } : { boot: '', id: raw };
  });

  let last = $state<BufferStream | null>(null);
  const detail = createQuery(() => ({
    queryKey: ['buffer', 'stream', ref?.boot ?? '', ref?.id ?? ''],
    enabled: !!ref,
    placeholderData: undefined,
    retry: false,
    queryFn: async ({ signal }) => {
      const res = await api<{ boot_id: string; item: BufferStream | null }>(`/media-buffer/streams/${encodeURIComponent(ref!.id)}`, { query: { boot_id: ref!.boot || undefined }, signal });
      if (res.item) last = res.item;
      return res;
    },
    refetchInterval: (q) => (q.state.error ? false : 2000),
  }));

  let stream = $derived(detail.data?.item ?? last);
  let gone = $derived(detail.error instanceof ApiError ? detail.error.code : null);
  let st = $derived(stream ? streamState(stream) : null);

  function close() {
    last = null;
    setQuery({ stream: null });
  }
</script>

<Sheet open={!!ref && !selectedMedia()} onclose={close} title={t('stream.title', { id: ref?.id ?? '' })} subtitle={stream?.username ?? undefined} width="lg">
  {#if gone === 'stream_not_found'}
    <Notice tone="neutral" role="status" class="mb-4">{t('stream.finished')}</Notice>
  {:else if gone === 'stale_boot'}
    <Notice tone="warning" size="sm" role="status" class="mb-4">{t('stream.stale_boot')}</Notice>
  {:else if detail.error}
    <Notice tone="critical" size="sm" class="mb-4">{detail.error.message}</Notice>
  {/if}

  {#if stream && st}
    <section aria-label={t('stream.region', { id: stream.stream_id })}>
      <MediaTitle id={stream.item_id} source={stream.source_ref} size="lg" sub={`${stream.username ?? '—'} · ${stream.device ?? ''}`} />

      <div class="mt-5 flex items-center gap-2 text-sm font-medium"><StatusDot tone={st.tone} />{st.text}</div>

      <!-- Delivery pipeline -->
      <div class="mt-4 grid grid-cols-[1fr_auto_1fr_auto_1fr] items-center gap-2" role="img" aria-label={t('stream.pipeline_label', { state: st.text })}>
        {#each [{ key: 'upstream', icon: Server, label: t('stream.node.upstream'), sub: t('stream.read', { bytes: bytes(stream.bytes_read) }) }, { key: 'gateway', icon: Layers, label: t('stream.node.gateway'), sub: t('stream.queued', { bytes: bytes(stream.queued_bytes) }) }, { key: 'client', icon: MonitorPlay, label: t('stream.node.client'), sub: t('stream.sent', { bytes: bytes(stream.bytes_written) }) }] as node, i (node.key)}
          {#if i > 0}<ArrowRight class="size-4 text-ink-3" />{/if}
          <div class="border p-3 text-center {st.side === node.key ? 'border-warning' : 'border-line'}">
            <node.icon class="mx-auto size-5 {st.side === node.key ? 'text-warning-ink' : 'text-ink-2'}" />
            <p class="mt-1.5 text-xs font-medium">{node.label}</p>
            <p class="num mt-0.5 text-[11px] text-ink-3">{node.sub}</p>
            {#if st.side === node.key}<p class="mt-1 text-[11px] font-medium text-warning-ink">{t('stream.slow_here')}</p>{/if}
          </div>
        {/each}
      </div>

      <div class="mt-5">
        <div class="mb-1.5 flex justify-between text-xs text-ink-2">
          <span>{t('stream.buffer_fill')}</span>
          <span class="num">{bytes(stream.queued_bytes)} / {bytes(stream.private_base_bytes + stream.target_bytes)}</span>
        </div>
        <Progress value={fill(stream)} label={t('stream.buffer_fill')} />
      </div>

      <div class="mt-5">
        <KeyValue
          cols={3}
          items={[
            { label: t('stream.health'), snippet: health },
            { label: t('stream.mode'), value: tx(`mode.${stream.media_mode}`, stream.media_mode) },
            { label: t('stream.age'), value: duration(stream.age_ms / 1000) },
            { label: t('stream.started'), value: dateTime(stream.started_at, true) },
            { label: t('stream.wait'), value: stream.wait_condition === 'none' ? t('common.none') : `${tx(`wait.${stream.wait_condition}`, humanize(stream.wait_condition))} · ${ms(stream.wait_duration_ms)}` },
            { label: t('stream.memory'), value: bytes(stream.owned_bytes) },
          ]}
        />
      </div>

      <details class="mt-6 border border-line">
        <summary class="cursor-pointer px-3 py-2 text-sm font-medium">{t('stream.technical')}</summary>
        <div class="border-t border-line p-3">
          <KeyValue
            cols={2}
            items={[
              { label: 'stream_id', value: stream.stream_id, mono: true },
              { label: 'boot_id', value: stream.boot_id, mono: true },
              { label: 'transfer_id', value: stream.transfer_id ?? '—', mono: true },
              { label: 'state', value: stream.state, mono: true },
              { label: 'producer_state', value: stream.producer_state, mono: true },
              { label: 'consumer_state', value: stream.consumer_state, mono: true },
              { label: 'allocation_blocker', value: stream.allocation_blocker, mono: true },
              { label: 'target_bytes', value: bytes(stream.target_bytes), mono: true },
              { label: 'owned_bytes', value: bytes(stream.owned_bytes), mono: true },
              { label: 'debt_bytes', value: bytes(stream.debt_bytes), mono: true },
              { label: 'private_base_bytes', value: bytes(stream.private_base_bytes), mono: true },
              { label: 'writing_bytes', value: bytes(stream.writing_bytes), mono: true },
              { label: 'health_reasons', value: stream.health_reasons.join(', ') || '—', mono: true },
            ]}
          />
        </div>
      </details>
      {#if stream.transfer_id}
        <a class="link mt-4 inline-block text-sm" href={href('/playback', { tab: 'now' })}>{t('stream.open_playback')}</a>
      {/if}
    </section>
  {:else if !detail.error}
    <div class="h-48 animate-pulse bg-surface-2"></div>
  {/if}
</Sheet>

{#snippet health()}
  {#if stream}<Badge tone={healthTone(stream.health)} dot>{tx(`health.${stream.health}`, stream.health)}</Badge>{/if}
{/snippet}
