<script lang="ts">
  // KPI tile: an uppercase label, one monospace figure, an optional context
  // line and an optional live sparkline. The whole tile links when href is set.
  import type { Snippet } from 'svelte';
  import type { Tone } from './Badge.svelte';
  import StatusDot from './StatusDot.svelte';

  let {
    label,
    value,
    unit,
    sub,
    tone,
    href,
    chart,
    loading = false,
  }: { label: string; value: string; unit?: string; sub?: string; tone?: Tone; href?: string; chart?: Snippet; loading?: boolean } = $props();
</script>

<svelte:element
  this={href ? 'a' : 'div'}
  {href}
  class="card group flex min-w-0 flex-col justify-between gap-3 p-4 {href ? 'transition-colors hover:border-line-strong' : ''}"
>
  <div class="flex items-center gap-2">
    {#if tone}<StatusDot {tone} />{/if}
    <span class="eyebrow truncate">{label}</span>
  </div>
  <div class="flex flex-col gap-2 sm:flex-row sm:items-end sm:justify-between sm:gap-3">
    <div class="min-w-0">
      {#if loading}
        <div class="h-7 w-20 animate-pulse bg-surface-3"></div>
      {:else}
        <p class="mono-num truncate text-[22px] leading-7 text-ink">{value}{#if unit}<span class="ml-1 text-xs text-ink-3">{unit}</span>{/if}</p>
      {/if}
      {#if sub}<p class="mt-1 truncate text-xs text-ink-3">{sub}</p>{/if}
    </div>
    {#if chart}<div class="h-7 w-full shrink-0 sm:h-8 sm:w-24">{@render chart()}</div>{/if}
  </div>
</svelte:element>
