<script lang="ts">
  let { class: klass = 'h-4 w-full' }: { class?: string } = $props();
</script>

<div class="animate-pulse bg-surface-3/60 {klass}" aria-hidden="true"></div>
