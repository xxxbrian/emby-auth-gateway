<script lang="ts">
  // Tiny decorative trend for KPI tiles; the tile's number carries the value.
  let { values, color = '--ink-3', min = 0 }: { values: number[]; color?: string; min?: number } = $props();
  const W = 96;
  const H = 36;
  let path = $derived.by(() => {
    if (values.length < 2) return { line: '', area: '' };
    const max = Math.max(...values, min + 1e-9);
    const lo = Math.min(min, ...values);
    const x = (i: number) => (i / (values.length - 1)) * W;
    const y = (v: number) => H - 2 - ((v - lo) / (max - lo || 1)) * (H - 4);
    const pts = values.map((v, i) => `${x(i).toFixed(1)},${y(v).toFixed(1)}`);
    return { line: `M${pts.join('L')}`, area: `M0,${H}L${pts.join('L')}L${W},${H}Z` };
  });
</script>

<svg viewBox="0 0 {W} {H}" preserveAspectRatio="none" class="h-full w-full overflow-visible" aria-hidden="true">
  {#if path.line}
    <path d={path.line} fill="none" style="stroke: var({color})" stroke-width="1.25" vector-effect="non-scaling-stroke" stroke-linejoin="round" />
  {/if}
</svg>
