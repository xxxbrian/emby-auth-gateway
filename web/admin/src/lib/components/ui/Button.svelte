<script lang="ts">
  import type { Snippet } from 'svelte';
  import type { HTMLButtonAttributes } from 'svelte/elements';
  import { LoaderCircle } from '../../icons';

  type Variant = 'primary' | 'secondary' | 'ghost' | 'danger' | 'danger-ghost';
  let {
    variant = 'secondary',
    size = 'md',
    loading = false,
    href,
    icon,
    children,
    class: klass = '',
    ...rest
  }: HTMLButtonAttributes & {
    variant?: Variant;
    size?: 'sm' | 'md' | 'icon' | 'icon-sm';
    loading?: boolean;
    href?: string;
    icon?: Snippet;
    children?: Snippet;
  } = $props();

  const variants: Record<Variant, string> = {
    primary: 'bg-accent text-accent-ink border border-accent hover:opacity-90',
    secondary: 'text-ink border border-line-strong hover:bg-hover hover:border-ink-3',
    ghost: 'text-ink-2 border border-transparent hover:text-ink hover:bg-hover',
    danger: 'bg-critical text-white border border-critical hover:opacity-90',
    'danger-ghost': 'text-critical-ink border border-transparent hover:bg-critical-soft',
  };
  const sizes = { sm: 'h-7 px-2.5 text-xs gap-1.5', md: 'h-8 px-3 text-[13px] gap-2', icon: 'h-8 w-8', 'icon-sm': 'h-7 w-7' };
  let cls = $derived(
    `inline-flex items-center justify-center font-medium whitespace-nowrap select-none transition-colors disabled:opacity-40 ${variants[variant]} ${sizes[size]} ${klass}`,
  );
</script>

{#if href}
  <a {href} class={cls} aria-label={rest['aria-label']} title={rest.title}>
    {#if icon}{@render icon()}{/if}
    {#if children}{@render children()}{/if}
  </a>
{:else}
  <button type="button" class={cls} disabled={loading || rest.disabled} {...rest}>
    {#if loading}<LoaderCircle class="size-4 animate-spin" />{:else if icon}{@render icon()}{/if}
    {#if children}{@render children()}{/if}
  </button>
{/if}
