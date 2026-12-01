<script lang="ts">
  let { items, value, onchange, label, size = 'md' }: { items: { id: string; label: string }[]; value: string; onchange: (id: string) => void; label: string; size?: 'sm' | 'md' } = $props();
</script>

<div class="inline-flex border border-line-strong" role="group" aria-label={label}>
  {#each items as item, i (item.id)}
    <button
      type="button"
      aria-pressed={value === item.id}
      class="whitespace-nowrap transition-colors {i > 0 ? 'border-l border-line-strong' : ''} {size === 'sm' ? 'h-6 px-2 text-[11px]' : 'h-7 px-2.5 text-xs'} {value === item.id ? 'bg-surface-3 text-ink' : 'text-ink-3 hover:text-ink'}"
      onclick={() => onchange(item.id)}>{item.label}</button
    >
  {/each}
</div>
