<script lang="ts">
  import { CircleAlert, RotateCw } from '../../icons';
  import { t } from '../../i18n/index.svelte';
  import { errorText } from '../../ui.svelte';
  let { error, onretry, compact = false }: { error: unknown; onretry?: () => void; compact?: boolean } = $props();
</script>

<div role="alert" class="flex items-start gap-3 border border-critical/30 {compact ? 'p-2.5' : 'p-3'} text-[13px]">
  <CircleAlert class="mt-0.5 size-4 shrink-0 text-critical-ink" />
  <div class="min-w-0 flex-1">
    <p class="font-medium text-critical-ink">{t('common.load_failed')}</p>
    <p class="mt-0.5 break-words text-ink-2">{errorText(error)}</p>
  </div>
  {#if onretry}
    <button type="button" class="inline-flex shrink-0 items-center gap-1 px-2 py-1 text-xs text-ink-2 hover:bg-hover hover:text-ink" onclick={onretry}>
      <RotateCw class="size-3.5" />{t('common.retry')}
    </button>
  {/if}
</div>
