<script lang="ts">
  import ErrorState from './ErrorState.svelte';
  // Error panel with retry wired to a TanStack query. Callers decide when to
  // show it (usually `query.error && !query.data`) so stale data stays visible.
  let {
    query,
    class: klass = '',
  }: {
    query: { error: unknown; refetch: () => unknown; isFetchNextPageError?: boolean; fetchNextPage?: () => unknown };
    class?: string;
  } = $props();

  function retry() {
    // Refetch only reloads pages that have already succeeded.
    if (query.isFetchNextPageError && query.fetchNextPage) return query.fetchNextPage();
    return query.refetch();
  }
</script>

{#if klass}
  <div class={klass}><ErrorState error={query.error} onretry={retry} /></div>
{:else}
  <ErrorState error={query.error} onretry={retry} />
{/if}
