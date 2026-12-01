<script lang="ts">
  import type { Snippet } from 'svelte';
  import { Dialog } from 'bits-ui';
  import { X } from '../../icons';
  import { t } from '../../i18n/index.svelte';

  let {
    open,
    onclose,
    title,
    description,
    children,
    footer,
    size = 'md',
  }: { open: boolean; onclose: () => void; title: string; description?: string; children?: Snippet; footer?: Snippet; size?: 'sm' | 'md' | 'lg' } = $props();
  const widths = { sm: 'max-w-sm', md: 'max-w-lg', lg: 'max-w-2xl' };
</script>

<Dialog.Root {open} onOpenChange={(o) => !o && onclose()}>
  <Dialog.Portal>
    <Dialog.Overlay class="fixed inset-0 z-40 bg-black/60" />
    <Dialog.Content
      class="fixed top-1/2 left-1/2 z-50 flex max-h-[min(88dvh,760px)] w-[calc(100vw-2rem)] -translate-x-1/2 -translate-y-1/2 flex-col border border-line-strong bg-surface outline-none {widths[size]}"
    >
      <div class="flex items-start gap-3 px-5 pt-5 pb-2">
        <div class="min-w-0 flex-1">
          <Dialog.Title class="text-[15px] font-medium">{title}</Dialog.Title>
          {#if description}<Dialog.Description class="mt-1 text-sm text-ink-2">{description}</Dialog.Description>{/if}
        </div>
        <Dialog.Close class="-mt-1 -mr-1 inline-flex size-8 items-center justify-center text-ink-3 hover:bg-hover hover:text-ink" aria-label={t('common.close')}>
          <X class="size-4" />
        </Dialog.Close>
      </div>
      {#if children}<div class="min-h-0 overflow-y-auto px-5 py-3">{@render children()}</div>{/if}
      {#if footer}<div class="flex flex-wrap justify-end gap-2 px-5 pt-2 pb-5">{@render footer()}</div>{/if}
    </Dialog.Content>
  </Dialog.Portal>
</Dialog.Root>
