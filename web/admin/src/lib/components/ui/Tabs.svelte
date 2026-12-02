<script lang="ts" module>
  export interface TabItem {
    id: string;
    label: string;
    count?: number | string | null;
  }
</script>

<script lang="ts">
  // Underlined page tabs (ARIA tablist; the caller renders the selected TabPanel). Selection is owned by the caller,
  // usually mirrored into the URL.
  let { items, value, onchange, label }: { items: TabItem[]; value: string; onchange: (id: string) => void; label: string } = $props();

  function keydown(e: KeyboardEvent, i: number) {
    if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft') return;
    e.preventDefault();
    const next = items[(i + (e.key === 'ArrowRight' ? 1 : items.length - 1)) % items.length];
    onchange(next.id);
    (document.getElementById(`tab-${next.id}`) as HTMLElement | null)?.focus();
  }
</script>

<div class="scroll-x -mx-4 border-b border-line px-4 sm:mx-0 sm:px-0" role="tablist" aria-label={label}>
  <div class="flex min-w-max gap-6">
    {#each items as item, i (item.id)}
      <button
        id="tab-{item.id}"
        role="tab"
        type="button"
        aria-selected={value === item.id}
        aria-controls={value === item.id ? `panel-${item.id}` : undefined}
        tabindex={value === item.id ? 0 : -1}
        class="relative -mb-px flex h-9 items-center gap-2 border-b text-[13px] transition-colors {value === item.id ? 'border-ink text-ink' : 'border-transparent text-ink-3 hover:text-ink-2'}"
        onclick={() => onchange(item.id)}
        onkeydown={(e) => keydown(e, i)}
      >
        {item.label}
        {#if item.count != null && item.count !== ''}
          <span class="mono-num text-[11px] text-ink-3">{item.count}</span>
        {/if}
      </button>
    {/each}
  </div>
</div>
