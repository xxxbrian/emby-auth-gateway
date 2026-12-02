<script lang="ts">
  import Button from './Button.svelte';
  import { t } from '../../i18n/index.svelte';
  // Next-page button for TanStack infinite queries; renders nothing at the end.
  let {
    query,
    size,
    class: klass = 'flex justify-center',
  }: {
    query: { hasNextPage: boolean; isFetchingNextPage: boolean; fetchNextPage: () => unknown };
    size?: 'sm' | 'md';
    class?: string;
  } = $props();
</script>

{#if query.hasNextPage}
  <div class={klass}><Button {size} loading={query.isFetchingNextPage} onclick={() => query.fetchNextPage()}>{t('common.load_more')}</Button></div>
{/if}
