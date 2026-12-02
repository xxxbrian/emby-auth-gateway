<script lang="ts">
  import ErrorState from './ErrorState.svelte';
  // Error panel with retry wired to a TanStack query. Callers decide when to
  // show it (usually `query.error && !query.data`) so stale data stays visible.
  let {
    query,
    class: klass = '',
  }: {
    query: { error: unknown; refetch: () => unknown };
    class?: string;
  } = $props();
</script>

{#if klass}
  <div class={klass}><ErrorState error={query.error} onretry={() => query.refetch()} /></div>
{:else}
  <ErrorState error={query.error} onretry={() => query.refetch()} />
{/if}
