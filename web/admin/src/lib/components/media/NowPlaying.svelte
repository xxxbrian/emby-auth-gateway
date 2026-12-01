<script lang="ts">
  // Live playbacks (from the /live feed) joined with their media transfers to
  // show bitrate, progress and delivery method. A detail sheet explains the
  // delivery path for one playback.
  import { ChevronRight } from '../../icons';
  import { live, transferKey } from '../../live.svelte';
  import type { Playback, Transfer } from '../../api/types';
  import { cachedMedia } from '../../media.svelte';
  import { bytes, clock, mbps, relative, time } from '../../format';
  import { t, tx } from '../../i18n/index.svelte';
  import { href } from '../../router.svelte';
  import MediaTitle from './MediaTitle.svelte';
  import Badge from '../ui/Badge.svelte';
  import Progress from '../ui/Progress.svelte';
  import EmptyState from '../ui/EmptyState.svelte';
  import Sheet from '../ui/Sheet.svelte';
  import KeyValue from '../ui/KeyValue.svelte';
  import Skeleton from '../ui/Skeleton.svelte';

  let { limit, compact = false, userId, hideEmpty = false }: { limit?: number; compact?: boolean; userId?: string; hideEmpty?: boolean } = $props();

  interface Row {
    key: string;
    p: Playback;
    transfers: Transfer[];
    rate: number;
    runtime: number;
  }

  let rows = $derived.by<Row[]>(() => {
    const frame = live.frame;
    if (!frame) return [];
    // Each transfer belongs to exactly one playback: the same client session
    // and item, else the most recently reporting playback of that user+item.
    const owner = new Map<string, string>();
    const keyOf = (p: Playback) => `${p.session_id}|${p.item_id}|${p.started_at}`;
    for (const tr of frame.transfers) {
      const exact = frame.playbacks.find((p) => p.item_id === tr.item_id && p.session_id === tr.session_id);
      const loose = frame.playbacks.filter((p) => p.item_id === tr.item_id && p.user_id === tr.user_id).sort((a, b) => (a.last_seen < b.last_seen ? 1 : -1))[0];
      const p = exact ?? loose;
      if (p) owner.set(transferKey(tr), keyOf(p));
    }
    const list = [...frame.playbacks].filter((p) => !userId || p.user_id === userId).sort((a, b) => (a.started_at < b.started_at ? 1 : -1));
    return list.map((p) => {
      const transfers = frame.transfers.filter((tr) => owner.get(transferKey(tr)) === keyOf(p));
      const rate = transfers.reduce((sum, tr) => sum + (live.rates[transferKey(tr)] ?? 0), 0);
      const runtime = p.runtime_ticks || cachedMedia(p.item_id, p.source_ref)?.runtime_ticks || 0;
      return { key: `${p.session_id}|${p.item_id}|${p.started_at}`, p, transfers, rate, runtime };
    });
  });
  let shown = $derived(limit ? rows.slice(0, limit) : rows);

  let selectedKey = $state<string | null>(null);
  let selected = $derived(rows.find((r) => r.key === selectedKey) ?? null);

  function methodTone(m?: string) {
    return m === 'Transcode' ? 'warning' : m ? 'good' : 'neutral';
  }
</script>

{#if !live.frame}
  <div class="grid gap-3 {compact ? '' : 'sm:grid-cols-2 xl:grid-cols-3'}">
    {#each [0, 1] as i (i)}<div class="card space-y-3 p-4"><Skeleton class="h-12 w-2/3" /><Skeleton class="h-2 w-full" /></div>{/each}
  </div>
{:else if !rows.length}
  {#if !hideEmpty}<div class="card"><EmptyState title={t('playing.empty')} compact={compact} /></div>{/if}
{:else}
  <ul class="grid gap-3 {compact ? 'md:grid-cols-2' : 'sm:grid-cols-2 xl:grid-cols-3'}" aria-label={t('playing.title')}>
    {#each shown as row (row.key)}
      {@const p = row.p}
      <li class="card flex min-w-0 flex-col gap-3 p-4">
        <div class="flex items-start justify-between gap-3">
          <MediaTitle id={p.item_id} source={p.source_ref} fallback={p.item_name} user={p.user_id} size="lg" />
          <button type="button" class="-mr-1 shrink-0 p-1 text-ink-3 hover:bg-hover hover:text-ink" aria-label={t('playing.details_for', { name: p.item_name || p.item_id })} onclick={() => (selectedKey = row.key)}>
            <ChevronRight class="size-4" />
          </button>
        </div>
        <div class="flex items-center justify-between gap-3 text-xs text-ink-2">
          <a class="link min-w-0 truncate" href={href(`/users/${encodeURIComponent(p.user_id)}`)}>{p.username || p.user_id}</a>
          <span class="min-w-0 truncate text-ink-3">{p.device}</span>
        </div>
        <div>
          <Progress value={row.runtime ? p.position_ticks / row.runtime : null} label={t('playing.progress_for', { name: p.item_name || p.item_id })} tone={p.is_paused ? 'neutral' : 'accent'} />
          <div class="num mt-1.5 flex justify-between text-[11px] text-ink-3">
            <span>{clock(p.position_ticks)}{row.runtime ? ` / ${clock(row.runtime)}` : ''}</span>
            <span>{row.transfers.length ? mbps(row.rate) : t('playing.no_stream')}</span>
          </div>
        </div>
        <div class="flex flex-wrap gap-1.5">
          {#if p.is_paused}<Badge tone="neutral" dot>{t('playing.paused')}</Badge>{/if}
          {#if p.play_method}<Badge tone={methodTone(p.play_method)}>{tx(`method.${p.play_method}`, p.play_method)}</Badge>{/if}
          {#if p.transcoding}<Badge tone="warning">{t('playing.audio_conversion')}</Badge>{/if}
        </div>
      </li>
    {/each}
  </ul>
  {#if limit && rows.length > limit}
    <a class="link mt-3 inline-block text-sm" href={href('/playback', { tab: 'now' })}>{t('playing.view_all', { n: rows.length })}</a>
  {/if}
{/if}

<Sheet open={!!selected} onclose={() => (selectedKey = null)} title={t('playing.detail_title')} subtitle={selected?.p.item_name}>
  {#if selected}
    {@const p = selected.p}
    <MediaTitle id={p.item_id} source={p.source_ref} fallback={p.item_name} user={p.user_id} size="lg" />
    <div class="mt-5">
      <KeyValue
        items={[
          { label: t('common.user'), value: p.username || p.user_id },
          { label: t('common.device'), value: p.device || '—' },
          { label: t('playing.started'), value: `${time(p.started_at)} · ${relative(p.started_at)}` },
          { label: t('playing.last_report'), value: relative(p.last_seen) },
          { label: t('playing.position'), value: `${clock(p.position_ticks)}${selected.runtime ? ` / ${clock(selected.runtime)}` : ''}` },
          { label: t('playing.method'), value: p.play_method ? tx(`method.${p.play_method}`, p.play_method) : t('common.unknown') },
          { label: t('playing.bitrate'), value: selected.transfers.length ? mbps(selected.rate) : '—' },
        ]}
      />
    </div>
    {#if p.transcoding}
      <a class="link mt-4 inline-block text-sm" href={href('/performance', { tab: 'transcoding', job: p.transcoding.job_id, boot: p.transcoding.boot_id })}>{t('playing.open_conversion')}</a>
    {/if}
    <h4 class="mt-6 mb-2 eyebrow">{t('playing.streams')}</h4>
    {#if selected.transfers.length}
      <ul class="divide-y divide-line border border-line">
        {#each selected.transfers as tr (transferKey(tr))}
          <li class="space-y-1 px-3 py-2.5 text-sm">
            <div class="flex items-center justify-between gap-2">
              <span class="font-medium">{tx(`mode.${tr.media_mode}`, tr.media_mode)}</span>
              <span class="num text-xs text-ink-2">{mbps(live.rates[transferKey(tr)] ?? 0)}</span>
            </div>
            <p class="num text-xs text-ink-3">{t('playing.sent', { bytes: bytes(tr.bytes_out) })} · {t('playing.since', { time: relative(tr.started_at) })}</p>
            {#if tr.media_buffer}
              <a class="link text-xs" href={href('/performance', { tab: 'buffer', stream: `${tr.media_buffer.boot_id}:${tr.media_buffer.stream_id}` })}>{t('playing.open_buffer')}</a>
            {/if}
          </li>
        {/each}
      </ul>
    {:else}
      <p class="text-sm text-ink-3">{t('playing.no_stream_long')}</p>
    {/if}
  {/if}
</Sheet>
