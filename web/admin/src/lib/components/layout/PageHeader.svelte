<script lang="ts">
  import type { Snippet } from 'svelte';
  let { title, actions }: { title: string; actions?: Snippet } = $props();
</script>

<div class="mb-5 flex flex-wrap items-center justify-between gap-x-6 gap-y-3">
  <h1 class="text-lg font-medium tracking-tight">{title}</h1>
  {#if actions}<div class="flex flex-wrap items-center gap-2">{@render actions()}</div>{/if}
</div>
