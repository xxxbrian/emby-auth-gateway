<script lang="ts" module>
  export type Tone = 'good' | 'warning' | 'serious' | 'critical' | 'neutral' | 'accent';
</script>

<script lang="ts">
  // Status reads as a small square in the status color plus plain text;
  // neutral labels without a dot are hairline tags.
  import type { Snippet } from 'svelte';
  let { tone = 'neutral', dot = false, children, class: klass = '' }: { tone?: Tone; dot?: boolean; children: Snippet; class?: string } = $props();
  const dots: Record<Tone, string> = { good: 'bg-good', warning: 'bg-warning', serious: 'bg-serious', critical: 'bg-critical', neutral: 'bg-ink-3', accent: 'bg-ink' };
  let tag = $derived(tone === 'neutral' && !dot);
</script>

<span class="inline-flex items-center gap-1.5 text-xs whitespace-nowrap {tag ? 'border border-line px-1.5 leading-5 text-ink-2' : 'text-ink-2'} {tone === 'critical' ? 'text-critical-ink' : ''} {klass}">
  {#if !tag}<span class="size-1.5 shrink-0 {dots[tone]}" aria-hidden="true"></span>{/if}
  {@render children()}
</span>
