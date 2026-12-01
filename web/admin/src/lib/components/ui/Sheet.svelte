<script lang="ts">
  // Side panel on desktop, bottom sheet on phones. Escape, the close button
  // and the backdrop all call onclose; focus returns to the opener.
  import type { Snippet } from 'svelte';
  import { Dialog } from 'bits-ui';
  import { X } from '../../icons';
  import { t } from '../../i18n/index.svelte';

  let {
    open,
    onclose,
    title,
    subtitle,
    width = 'md',
    header,
    children,
    footer,
  }: { open: boolean; onclose: () => void; title: string; subtitle?: string; width?: 'md' | 'lg'; header?: Snippet; children: Snippet; footer?: Snippet } = $props();
</script>

<Dialog.Root {open} onOpenChange={(o) => !o && onclose()}>
  <Dialog.Portal>
    <Dialog.Overlay class="fixed inset-0 z-40 bg-black/60" />
    <Dialog.Content
      class="fixed z-50 flex flex-col border-line bg-surface outline-none max-sm:inset-x-0 max-sm:bottom-0 max-sm:max-h-[92dvh] max-sm:border-t sm:inset-y-0 sm:right-0 sm:border-l {width === 'lg' ? 'sm:w-[min(760px,100vw)]' : 'sm:w-[min(540px,100vw)]'}"
    >
      <div class="flex items-start gap-3 border-b border-line px-5 py-4">
        <div class="min-w-0 flex-1">
          <Dialog.Title class="truncate text-[15px] font-medium">{title}</Dialog.Title>
          {#if subtitle}<Dialog.Description class="mt-0.5 truncate text-xs text-ink-3">{subtitle}</Dialog.Description>{/if}
          {#if header}{@render header()}{/if}
        </div>
        <Dialog.Close class="-mr-1 inline-flex size-8 items-center justify-center text-ink-3 hover:bg-hover hover:text-ink" aria-label={t('common.close')}>
          <X class="size-4" />
        </Dialog.Close>
      </div>
      <div class="min-h-0 flex-1 overflow-y-auto overscroll-contain px-5 py-4">
        {@render children()}
      </div>
      {#if footer}
        <div class="flex flex-wrap justify-end gap-2 border-t border-line px-5 py-3 pb-[max(0.75rem,env(safe-area-inset-bottom))]">{@render footer()}</div>
      {/if}
    </Dialog.Content>
  </Dialog.Portal>
</Dialog.Root>
