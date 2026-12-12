<script lang="ts">
  import { Search } from '../lib/icons';
  import PageHeader from '../lib/components/layout/PageHeader.svelte';
  import TimeRangePicker from '../lib/components/layout/TimeRangePicker.svelte';
  import TabPanel from '../lib/components/ui/TabPanel.svelte';
  import Tabs from '../lib/components/ui/Tabs.svelte';
  import NowPlaying from '../lib/components/media/NowPlaying.svelte';
  import PlaybackHistory from '../lib/components/media/PlaybackHistory.svelte';
  import PlaybackSheet from '../lib/components/media/PlaybackSheet.svelte';
  import { live } from '../lib/live.svelte';
  import { router, setQuery } from '../lib/router.svelte';
  import { rollingRange, syncRangeFromURL } from '../lib/time.svelte';
  import { t } from '../lib/i18n/index.svelte';

  let tab = $derived(router.route.query.get('tab') === 'history' ? 'history' : 'now');
  let q = $derived(router.route.query.get('q') ?? '');
  let draft = $state(router.route.query.get('q') ?? '');
  let debounce: ReturnType<typeof setTimeout> | undefined;

  $effect(() => {
    void router.route.query;
    if (tab === 'history') syncRangeFromURL();
  });
  let range = $derived(rollingRange(300_000));

  function onSearch(value: string) {
    draft = value;
    clearTimeout(debounce);
    debounce = setTimeout(() => setQuery({ q: value.trim() || null }), 300);
  }
</script>

<PageHeader title={t('playback.title')}>
  {#snippet actions()}
    {#if tab === 'history'}<TimeRangePicker />{/if}
  {/snippet}
</PageHeader>

<div class="mb-4">
  <Tabs
    label={t('playback.title')}
    value={tab}
    onchange={(id) => setQuery({ tab: id }, { replace: true })}
    items={[
      { id: 'now', label: t('playback.tab.now'), count: live.frame?.playbacks.length ?? null },
      { id: 'history', label: t('playback.tab.history') },
    ]}
  />
</div>

<TabPanel {tab}>
  {#if tab === 'now'}
    <NowPlaying />
  {:else}
    <div class="relative mb-3 max-w-md">
      <Search class="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-ink-3" />
      <input class="field pl-9" type="search" placeholder={t('history.search')} aria-label={t('history.search')} value={draft} oninput={(e) => onSearch(e.currentTarget.value)} />
    </div>
    <PlaybackHistory search={q} from={range.from} to={range.to} rolling={range.preset !== null} />
  {/if}
</TabPanel>

<PlaybackSheet />
