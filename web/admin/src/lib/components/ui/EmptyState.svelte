<script lang="ts">
  import type { Snippet } from 'svelte';
  let { title, action, compact = false }: { title: string; action?: Snippet; compact?: boolean } = $props();
</script>

<div class="flex flex-col items-center justify-center text-center {compact ? 'py-6' : 'py-12'}">
  <p class="text-[13px] text-ink-3">{title}</p>
  {#if action}<div class="mt-4">{@render action()}</div>{/if}
</div>
