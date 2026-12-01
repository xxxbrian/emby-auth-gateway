<script lang="ts">
  // Shared time range: preset rows first, a custom absolute range below.
  import { Popover } from 'bits-ui';
  import { Calendar, Check, ChevronDown } from '../../icons';
  import { PRESETS, currentRange, rangeState, setAbsolute, setPreset, type Preset } from '../../time.svelte';
  import { t } from '../../i18n/index.svelte';
  import { dateTime } from '../../format';

  let open = $state(false);
  let from = $state('');
  let to = $state('');
  let sel = rangeState();

  let label = $derived(sel.preset ? t(`range.${sel.preset}` as 'range.24h') : `${dateTime(sel.from)} – ${dateTime(sel.to)}`);

  function local(d: Date): string {
    const p = (n: number) => String(n).padStart(2, '0');
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
  }
  $effect(() => {
    if (!open) return;
    const r = currentRange();
    from = local(r.from);
    to = local(r.to);
  });
  function pick(p: Preset) {
    setPreset(p);
    open = false;
  }
  function apply() {
    const f = new Date(from);
    const tt = new Date(to);
    if (Number.isNaN(f.getTime()) || Number.isNaN(tt.getTime()) || f >= tt) return;
    setAbsolute(f, tt);
    open = false;
  }
</script>

<Popover.Root bind:open>
  <Popover.Trigger class="inline-flex h-8 items-center gap-2 border border-line-strong px-3 text-[13px] hover:bg-hover" aria-label={t('range.label')}>
    <Calendar class="size-3.5 text-ink-3" /><span class="max-w-[16rem] truncate">{label}</span><ChevronDown class="size-3.5 text-ink-3" />
  </Popover.Trigger>
  <Popover.Portal>
    <Popover.Content align="end" sideOffset={6} class="z-50 w-72 border border-line-strong bg-surface">
      <ul role="listbox" aria-label={t('range.label')}>
        {#each PRESETS as p (p)}
          <li role="option" aria-selected={sel.preset === p}>
            <button type="button" class="flex h-8 w-full items-center justify-between px-3 text-[13px] hover:bg-hover" onclick={() => pick(p)}>
              <span class={sel.preset === p ? 'text-ink' : 'text-ink-2'}>{t(`range.${p}` as 'range.24h')}</span>
              {#if sel.preset === p}<Check class="size-3.5 text-ink" />{/if}
            </button>
          </li>
        {/each}
      </ul>
      <form class="space-y-2 border-t border-line p-3" onsubmit={(e) => { e.preventDefault(); apply(); }}>
        <p class="eyebrow">{t('range.custom')}</p>
        <label class="block text-xs text-ink-2">{t('range.from')}<input class="field mt-1 h-8 text-sm" type="datetime-local" bind:value={from} /></label>
        <label class="block text-xs text-ink-2">{t('range.to')}<input class="field mt-1 h-8 text-sm" type="datetime-local" bind:value={to} /></label>
        <button type="submit" class="h-8 w-full bg-accent text-[13px] text-accent-ink hover:opacity-90">{t('range.apply')}</button>
      </form>
    </Popover.Content>
  </Popover.Portal>
</Popover.Root>
