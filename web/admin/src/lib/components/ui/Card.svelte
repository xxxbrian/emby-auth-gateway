<script lang="ts">
  import type { Snippet } from 'svelte';
  let {
    title,
    actions,
    children,
    padded = true,
    class: klass = '',
    id,
    label,
  }: { title?: string; actions?: Snippet; children: Snippet; padded?: boolean; class?: string; id?: string; label?: string } = $props();
</script>

<section class="card min-w-0 {klass}" {id} aria-label={label ?? title}>
  {#if title || actions}
    <header class="flex min-h-10 flex-wrap items-center justify-between gap-x-4 gap-y-2 border-b border-line px-4">
      {#if title}<h2 class="eyebrow">{title}</h2>{/if}
      {#if actions}<div class="flex shrink-0 items-center gap-2 py-1.5">{@render actions()}</div>{/if}
    </header>
  {/if}
  <div class={padded ? 'p-4' : ''}>
    {@render children()}
  </div>
</section>
