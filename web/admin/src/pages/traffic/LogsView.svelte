<script lang="ts">
  // Recorded requests and failures (audit_logs). The audit API is bounded to
  // a 24 h window, so logs keep their own window separate from the charts.
  import { createInfiniteQuery, createQuery } from '@tanstack/svelte-query';
  import { CircleAlert, TriangleAlert, Info, ChevronLeft, ChevronRight, SlidersHorizontal } from '../../lib/icons';
  import Card from '../../lib/components/ui/Card.svelte';
  import Segmented from '../../lib/components/ui/Segmented.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import Sheet from '../../lib/components/ui/Sheet.svelte';
  import KeyValue from '../../lib/components/ui/KeyValue.svelte';
  import Badge from '../../lib/components/ui/Badge.svelte';
  import EmptyState from '../../lib/components/ui/EmptyState.svelte';
  import ErrorState from '../../lib/components/ui/ErrorState.svelte';
  import { api } from '../../lib/api/client.svelte';
  import type { AuditPage, AuditRecord } from '../../lib/api/types';
  import { bytes, dateTime, ms, time, humanize } from '../../lib/format';
  import { t, tx } from '../../lib/i18n/index.svelte';
  import { href, router, setQuery } from '../../lib/router.svelte';
  import { clockState, validDate } from '../../lib/time.svelte';

  const WINDOWS: Record<string, number> = { '15m': 900, '1h': 3600, '6h': 21600, '24h': 86400 };
  const MAX_SPAN_MS = WINDOWS['24h'] * 1000;
  let q = $derived(router.route.query);
  let view = $derived(q.get('view') === 'audit' ? 'audit' : 'errors');
  let presetWindow = $derived(q.get('window') && WINDOWS[q.get('window')!] ? q.get('window')! : null);
  // A hand-edited or truncated link must not break the page: start/end count
  // only when both parse, start < end and the span fits the audit API's 24 h.
  let custom = $derived.by(() => {
    const from = validDate(q.get('start'));
    const to = validDate(q.get('end'));
    return from && to && from < to && to.getTime() - from.getTime() <= MAX_SPAN_MS ? { from, to } : null;
  });
  let win = $derived(presetWindow ?? (custom ? 'custom' : '24h'));
  $effect(() => {
    if (!presetWindow && !custom && (q.get('start') || q.get('end'))) setQuery({ start: null, end: null });
  });
  let filters = $derived({ direction: q.get('direction') ?? '', error_kind: q.get('error_kind') ?? '', event: q.get('event') ?? '', user_id: q.get('user_id') ?? '' });
  let activeFilters = $derived(Object.values(filters).filter(Boolean).length);
  let showFilters = $state(false);
  let draft = $state({ direction: '', error_kind: '', event: '', user_id: '' });
  $effect(() => {
    if (showFilters) draft = { ...filters };
  });

  let span = $derived.by(() => {
    if (win === 'custom' && custom) return custom;
    const now = Math.floor(clockState.now / 60_000) * 60_000 + 60_000;
    return { from: new Date(now - WINDOWS[win] * 1000), to: new Date(now) };
  });

  const records = createInfiniteQuery(() => ({
    queryKey: ['audit', view, span.from.toISOString(), span.to.toISOString(), filters],
    initialPageParam: '',
    queryFn: ({ pageParam, signal }) =>
      api<AuditPage>('/audit', { query: { view, from: span.from.toISOString(), to: span.to.toISOString(), limit: 50, cursor: pageParam || undefined, ...filters }, signal }),
    getNextPageParam: (last: AuditPage) => (last.has_more ? last.next_cursor : undefined),
  }));
  let rows = $derived(records.data?.pages.flatMap((p) => p.items) ?? []);

  let recordId = $derived(q.get('record'));
  const record = createQuery(() => ({
    queryKey: ['audit', 'record', recordId],
    enabled: !!recordId,
    placeholderData: undefined,
    queryFn: ({ signal }) => api<AuditRecord>(`/audit/${encodeURIComponent(recordId!)}`, { signal }),
  }));

  function shift(dir: -1 | 1) {
    const len = span.to.getTime() - span.from.getTime();
    const from = new Date(span.from.getTime() + dir * len);
    const to = new Date(span.to.getTime() + dir * len);
    setQuery({ window: null, start: from.toISOString(), end: to.toISOString() });
  }
  function applyFilters(e: SubmitEvent) {
    e.preventDefault();
    setQuery({ direction: draft.direction || null, error_kind: draft.error_kind.trim() || null, event: draft.event.trim() || null, user_id: draft.user_id.trim() || null });
    showFilters = false;
  }
  function label(r: AuditRecord): string {
    const code = r.error_kind || r.event;
    return tx(`event.${code}`, humanize(code));
  }
  const icons = { error: CircleAlert, warning: TriangleAlert, info: Info };
  const iconTone = { error: 'text-critical-ink', warning: 'text-warning-ink', info: 'text-ink-3' };
</script>

<div class="mb-3 flex flex-wrap items-center gap-2">
  <Segmented label={t('logs.view')} value={view} onchange={(v) => setQuery({ view: v, record: null })} items={[{ id: 'errors', label: t('logs.errors') }, { id: 'audit', label: t('logs.all') }]} />
  <Segmented label={t('logs.window')} value={win} onchange={(v) => setQuery({ window: v, start: null, end: null })} items={Object.keys(WINDOWS).map((w) => ({ id: w, label: w }))} />
  <div class="flex items-center">
    <Button size="icon" variant="ghost" aria-label={t('logs.previous')} onclick={() => shift(-1)}><ChevronLeft class="size-4" /></Button>
    <Button size="icon" variant="ghost" aria-label={t('logs.next')} onclick={() => shift(1)} disabled={span.to.getTime() >= Date.now()}><ChevronRight class="size-4" /></Button>
  </div>
  <Button onclick={() => (showFilters = true)}>
    {#snippet icon()}<SlidersHorizontal class="size-4" />{/snippet}
    {t('logs.filters')}{#if activeFilters}<span class="num bg-accent px-1.5 text-[11px] text-accent-ink">{activeFilters}</span>{/if}
  </Button>
  <span class="text-xs text-ink-3">{dateTime(span.from)} – {dateTime(span.to)}</span>
</div>


<Card padded={false} label={t('logs.records')}>
  {#if records.error && !rows.length}
    <div class="p-4"><ErrorState error={records.error} onretry={() => records.refetch()} /></div>
  {:else if records.isPending}
    <div class="h-40 animate-pulse"></div>
  {:else if !rows.length}
    <EmptyState title={view === 'errors' ? t('logs.no_errors') : t('logs.no_records')} />
  {:else}
    <ul class="divide-y divide-line">
      {#each rows as r (r.id)}
        {@const Icon = icons[r.severity]}
        <li>
          <button type="button" class="flex w-full items-start gap-3 px-4 py-3 text-left hover:bg-hover sm:px-5" onclick={() => setQuery({ record: r.id }, { replace: false })} aria-label={`${label(r)} ${r.id}`}>
            <Icon class="mt-0.5 size-4 shrink-0 {iconTone[r.severity]}" />
            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-baseline gap-x-2">
                <span class="text-sm font-medium">{label(r)}</span>
                {#if r.status}<span class="num text-xs text-ink-3">HTTP {r.status}</span>{/if}
                {#if r.response_committed && r.is_error}<Badge tone="warning">{t('logs.interrupted')}</Badge>{/if}
              </div>
              <p class="truncate text-xs text-ink-3">{[r.direction ? tx(`direction.${r.direction}`, r.direction) : '', r.method && r.path ? `${r.method} ${r.path}` : '', r.message].filter(Boolean).join(' · ')}</p>
            </div>
            <span class="num shrink-0 text-xs text-ink-3">{time(r.created, true)}</span>
          </button>
        </li>
      {/each}
    </ul>
    <div class="flex items-center justify-between border-t border-line px-4 py-2.5 text-xs text-ink-3 sm:px-5">
      <span>{t('logs.loaded', { n: rows.length })}</span>
      {#if records.hasNextPage}<Button size="sm" loading={records.isFetchingNextPage} onclick={() => records.fetchNextPage()}>{t('common.load_more')}</Button>{/if}
    </div>
  {/if}
</Card>

<Sheet open={showFilters} onclose={() => (showFilters = false)} title={t('logs.filters')}>
  <form id="log-filters" class="space-y-4" onsubmit={applyFilters}>
    <div>
      <label class="label" for="f-direction">{t('logs.direction')}</label>
      <select id="f-direction" class="field" bind:value={draft.direction}>
        <option value="">{t('common.all')}</option>
        <option value="upstream">{t('direction.upstream')}</option>
        <option value="downstream">{t('direction.downstream')}</option>
      </select>
    </div>
    <div><label class="label" for="f-kind">{t('logs.error_code')}</label><input id="f-kind" class="field" maxlength="80" bind:value={draft.error_kind} /></div>
    <div><label class="label" for="f-event">{t('logs.event')}</label><input id="f-event" class="field" maxlength="255" bind:value={draft.event} /></div>
    <div><label class="label" for="f-user">{t('logs.user_id')}</label><input id="f-user" class="field" maxlength="80" bind:value={draft.user_id} /></div>
  </form>
  {#snippet footer()}
    <Button onclick={() => { draft = { direction: '', error_kind: '', event: '', user_id: '' }; }}>{t('common.clear')}</Button>
    <Button variant="primary" type="submit" form="log-filters">{t('logs.apply')}</Button>
  {/snippet}
</Sheet>

<Sheet open={!!recordId} onclose={() => setQuery({ record: null })} title={record.data ? label(record.data) : t('logs.record')}>
  <section aria-label={t('logs.record_details')}>
    {#if record.error}
      <ErrorState error={record.error} />
    {:else if record.data}
      {@const r = record.data}
      {#if r.message}<p class="mb-4 border-l-2 border-line-strong py-0.5 pl-3 text-sm break-words">{r.message}</p>{/if}
      {#if r.response_committed && r.is_error}<p class="mb-4 border-l-2 border-warning py-0.5 pl-3 text-[13px] text-warning-ink">{t('logs.committed_note')}</p>{/if}
      <KeyValue
        items={[
          { label: t('logs.time'), value: dateTime(r.created, true) },
          { label: t('logs.event'), value: r.event, mono: true },
          { label: t('logs.error_code'), value: r.error_kind || '—', mono: true },
          { label: t('logs.direction'), value: r.direction ? tx(`direction.${r.direction}`, r.direction) : '—' },
          { label: t('logs.http_status'), value: `${r.status ?? '—'} / ${r.upstream_status ?? '—'}` },
          { label: t('logs.duration'), value: r.duration_ms != null ? ms(r.duration_ms) : '—' },
          { label: t('logs.bytes'), value: r.bytes_transferred != null ? bytes(r.bytes_transferred) : '—' },
          { label: t('logs.request'), value: r.method || r.path ? `${r.method ?? ''} ${r.path ?? ''}` : '—', mono: true, full: true },
          { label: t('common.user'), snippet: user },
          { label: t('logs.remote_ip'), value: r.remote_ip || '—', mono: true },
          { label: t('logs.record_id'), value: r.id, mono: true },
        ]}
      />
    {:else}
      <div class="h-40 animate-pulse bg-surface-2"></div>
    {/if}
  </section>
</Sheet>

{#snippet user()}
  {#if record.data?.gateway_user_id}
    <a class="link" href={href(`/users/${encodeURIComponent(record.data.gateway_user_id)}`)}>{record.data.gateway_user_id}</a>
  {:else}{record.data?.synthetic_user_id || '—'}{/if}
{/snippet}
