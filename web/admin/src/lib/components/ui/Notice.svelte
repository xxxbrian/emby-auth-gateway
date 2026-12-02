<script lang="ts">
  import type { Snippet } from 'svelte';
  // Left-rule note. critical/warning/good announce themselves to assistive tech.
  let {
    tone = 'neutral',
    class: klass = '',
    size = 'md',
    role,
    testid,
    bare = false,
    children,
  }: {
    tone?: 'neutral' | 'muted' | 'plain' | 'critical' | 'warning' | 'good';
    class?: string;
    size?: 'sm' | 'md';
    role?: 'status' | 'alert';
    testid?: string;
    /** Keep the rule colour but leave the text colour to the content. */
    bare?: boolean;
    children: Snippet;
  } = $props();
  const rule = { neutral: 'border-line-strong', muted: 'border-line-strong', plain: 'border-line-strong', critical: 'border-critical', warning: 'border-warning', good: 'border-good' };
  const text = { neutral: 'text-ink-2', muted: 'text-ink-3', plain: '', critical: 'text-critical-ink', warning: 'text-warning-ink', good: '' };
  let r = $derived(role ?? (tone === 'critical' ? 'alert' : undefined));
</script>

<div class="border-l-2 py-0.5 pl-3 {size === 'sm' ? 'text-[13px]' : 'text-sm'} {rule[tone]} {bare ? '' : text[tone]} {klass}" role={r} data-testid={testid}>{@render children()}</div>
