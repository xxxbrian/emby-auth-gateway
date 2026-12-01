<script lang="ts">
  import type { Snippet } from 'svelte';
  // Definition grid. Values may be plain text or snippets.
  let { items, cols = 2 }: { items: { label: string; value?: string | number | null; snippet?: Snippet; mono?: boolean; full?: boolean }[]; cols?: 1 | 2 | 3 } = $props();
  const grid = { 1: 'grid-cols-1', 2: 'grid-cols-1 sm:grid-cols-2', 3: 'grid-cols-2 sm:grid-cols-3' };
</script>

<dl class="grid gap-x-6 gap-y-3 {grid[cols]}">
  {#each items as item (item.label)}
    <div class="min-w-0 {item.full ? 'col-span-full' : ''}">
      <dt class="eyebrow">{item.label}</dt>
      <dd class="mt-1 text-[13px] break-words text-ink {item.mono ? 'font-mono text-xs' : ''}">
        {#if item.snippet}{@render item.snippet()}{:else}{item.value ?? '—'}{/if}
      </dd>
    </div>
  {/each}
</dl>
