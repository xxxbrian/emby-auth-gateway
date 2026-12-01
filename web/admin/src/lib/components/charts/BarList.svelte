<script lang="ts" module>
  export interface BarRow {
    id: string;
    label: string;
    value: number;
    display: string;
    sub?: string;
    href?: string;
    onclick?: () => void;
  }
</script>

<script lang="ts">
  // Ranked horizontal bars (single series, one color) with the value as text.
  let { rows, color = '--ink-3' }: { rows: BarRow[]; color?: string } = $props();
  let max = $derived(Math.max(1, ...rows.map((r) => r.value)));
</script>

<ol class="space-y-2.5">
  {#each rows as row (row.id)}
    <li>
      <svelte:element
        this={row.href ? 'a' : row.onclick ? 'button' : 'div'}
        href={row.href}
        type={row.onclick ? 'button' : undefined}
        role={row.onclick ? 'button' : row.href ? 'link' : undefined}
        onclick={row.onclick}
        class="group block w-full text-left {row.href || row.onclick ? 'cursor-pointer' : ''}"
      >
        <div class="mb-1 flex items-baseline justify-between gap-3 text-[13px]">
          <span class="min-w-0 truncate {row.href || row.onclick ? 'group-hover:underline' : ''}">{row.label}</span>
          <span class="mono-num shrink-0 text-xs text-ink-2">{row.display}</span>
        </div>
        <div class="h-0.5 bg-surface-3">
          <div class="h-full" style="width: {Math.max(2, (row.value / max) * 100)}%; background: var({color})"></div>
        </div>
        {#if row.sub}<p class="mt-1 truncate text-xs text-ink-3">{row.sub}</p>{/if}
      </svelte:element>
    </li>
  {/each}
</ol>
