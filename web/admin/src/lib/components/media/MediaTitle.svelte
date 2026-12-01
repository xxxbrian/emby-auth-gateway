<script lang="ts">
  // Poster + title + context line for a catalogue item. Metadata loads in
  // batches when the row is on screen; the fallback name (from playback
  // reports) shows until then. Clicking opens the media detail sheet.
  import { Film } from '../../icons';
  import { cachedMedia, openMedia, requestMedia, visibility } from '../../media.svelte';
  import { episode } from '../../format';
  import { t } from '../../i18n/index.svelte';

  let {
    id,
    source = null,
    fallback = '',
    user = null,
    size = 'md',
    sub,
    interactive = true,
  }: { id: string | null | undefined; source?: string | null; fallback?: string | null; user?: string | null; size?: 'sm' | 'md' | 'lg'; sub?: string; interactive?: boolean } = $props();

  let visible = $state(false);
  let imgFailed = $state(false);
  let item = $derived(cachedMedia(id, source));

  $effect(() => {
    if (!visible || !id) return;
    requestMedia(id, source);
    const timer = setInterval(() => requestMedia(id, source), 10_000);
    return () => clearInterval(timer);
  });
  $effect(() => {
    void item?.image;
    imgFailed = false;
  });

  let title = $derived(item?.name || fallback || (id ? `#${id}` : t('media.unknown')));
  // Metadata not loaded yet and nothing to fall back to: show a placeholder
  // instead of a raw ID.
  let pending = $derived(!item && !fallback && !!id && !!source);
  let context = $derived.by(() => {
    if (sub) return sub;
    if (!item) return '';
    if (item.status === 'missing') return t('media.status.missing');
    if (item.status === 'source_changed') return t('media.status.source_changed');
    if (item.status === 'unavailable' && !item.name) return t('media.status.loading_slow');
    const parts = [item.series_name, episode(item.season_number, item.episode_number), item.production_year].filter(Boolean);
    return parts.join(' · ');
  });
  const dims = { sm: 'h-10 w-7', md: 'h-12 w-8', lg: 'h-16 w-11' };
</script>

<svelte:element
  this={interactive && id ? 'button' : 'div'}
  type={interactive && id ? 'button' : undefined}
  role={interactive && id ? 'button' : undefined}
  use:visibility={(v: boolean) => (visible = v)}
  onclick={interactive && id ? () => openMedia({ id: id!, source, user }) : undefined}
  aria-label={interactive && id ? t('media.view', { name: title }) : undefined}
  class="group flex max-w-full min-w-0 items-center gap-3 overflow-hidden text-left {interactive && id ? 'cursor-pointer' : ''}"
>
  <span class="relative flex shrink-0 items-center justify-center overflow-hidden bg-surface-2 ring-1 ring-line {dims[size]}">
    {#if item?.image && !imgFailed && visible}
      <img src={item.image} alt="" loading="lazy" decoding="async" class="h-full w-full object-cover" onerror={() => (imgFailed = true)} />
    {:else}
      <Film class="size-4 text-ink-3" />
    {/if}
  </span>
  <span class="min-w-0">
    {#if pending}
      <span class="block h-3.5 w-32 animate-pulse bg-surface-3" aria-hidden="true"></span>
      <span class="sr-only">{t('common.loading')}</span>
    {:else}
      <span class="block truncate text-sm font-medium text-ink {interactive && id ? 'group-hover:underline' : ''}">{title}</span>
    {/if}
    {#if context}<span class="block truncate text-xs text-ink-3">{context}</span>{/if}
  </span>
</svelte:element>
