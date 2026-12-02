<script lang="ts">
  import type { Snippet } from 'svelte';
  // Panel for the selected Tabs item; ids match the wiring in Tabs.svelte.
  let { tab, children }: { tab: string; children: Snippet } = $props();
</script>

<div role="tabpanel" id="panel-{tab}" aria-labelledby="tab-{tab}">{@render children()}</div>
