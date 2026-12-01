<script lang="ts">
  import type { Tone } from './Badge.svelte';
  let { tone = 'neutral', pulse = false, label }: { tone?: Tone; pulse?: boolean; label?: string } = $props();
  const colors: Record<Tone, string> = { good: 'bg-good', warning: 'bg-warning', serious: 'bg-serious', critical: 'bg-critical', neutral: 'bg-ink-3', accent: 'bg-ink' };
</script>

<span class="relative inline-flex size-2 shrink-0" role={label ? 'img' : undefined} aria-label={label} aria-hidden={label ? undefined : 'true'}>
  {#if pulse}<span class="absolute inset-0 animate-ping opacity-50 {colors[tone]}"></span>{/if}
  <span class="relative inline-flex size-2 {colors[tone]}"></span>
</span>
