<script lang="ts">
  let { value, label, tone = 'accent', class: klass = '' }: { value: number | null; label: string; tone?: 'accent' | 'good' | 'warning' | 'critical' | 'neutral'; class?: string } = $props();
  const tones = { accent: 'bg-ink', good: 'bg-good', warning: 'bg-warning', critical: 'bg-critical', neutral: 'bg-ink-3' };
  let pct = $derived(value == null ? null : Math.max(0, Math.min(100, value * 100)));
</script>

<div
  class="h-0.5 w-full overflow-hidden bg-surface-3 {klass}"
  role="progressbar"
  aria-label={label}
  aria-valuemin={0}
  aria-valuemax={100}
  aria-valuenow={pct == null ? undefined : Math.round(pct * 100) / 100}
>
  {#if pct != null}<div class="h-full {tones[tone]} transition-[width] duration-500" style="width: {pct}%"></div>{/if}
</div>
