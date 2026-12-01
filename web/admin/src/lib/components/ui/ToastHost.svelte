<script lang="ts">
  import { CircleCheck, CircleAlert, Info, X } from '../../icons';
  import { toasts, dismissToast } from '../../ui.svelte';
  import { t } from '../../i18n/index.svelte';
</script>

<div class="pointer-events-none fixed inset-x-0 bottom-[calc(4.5rem+env(safe-area-inset-bottom))] z-[60] flex flex-col items-center gap-2 px-4 lg:right-4 lg:bottom-4 lg:left-auto lg:items-end" aria-live="polite">
  {#each toasts.items as item (item.id)}
    <div class="pointer-events-auto flex w-full max-w-sm items-start gap-3 border border-line-strong bg-surface p-3" role={item.kind === 'error' ? 'alert' : 'status'}>
      {#if item.kind === 'success'}<CircleCheck class="mt-0.5 size-4 shrink-0 text-good-ink" />{:else if item.kind === 'error'}<CircleAlert class="mt-0.5 size-4 shrink-0 text-critical-ink" />{:else}<Info class="mt-0.5 size-4 shrink-0 text-ink-2" />{/if}
      <div class="min-w-0 flex-1 text-sm">
        <p>{item.title}</p>
        {#if item.detail}<p class="mt-0.5 break-words text-xs text-ink-2">{item.detail}</p>{/if}
      </div>
      <button type="button" class="text-ink-3 hover:text-ink" aria-label={t('common.dismiss')} onclick={() => dismissToast(item.id)}><X class="size-4" /></button>
    </div>
  {/each}
</div>
