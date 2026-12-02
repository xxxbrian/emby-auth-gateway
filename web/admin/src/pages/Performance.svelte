<script lang="ts">
  import PageHeader from '../lib/components/layout/PageHeader.svelte';
  import TimeRangePicker from '../lib/components/layout/TimeRangePicker.svelte';
  import TabPanel from '../lib/components/ui/TabPanel.svelte';
  import Tabs from '../lib/components/ui/Tabs.svelte';
  import BufferView from './performance/BufferView.svelte';
  import TranscodingView from './performance/TranscodingView.svelte';
  import SubtitlesView from './performance/SubtitlesView.svelte';
  import { live } from '../lib/live.svelte';
  import { router, setQuery } from '../lib/router.svelte';
  import { syncRangeFromURL } from '../lib/time.svelte';
  import { t } from '../lib/i18n/index.svelte';

  const TABS = ['buffer', 'transcoding', 'subtitles'] as const;
  let tab = $derived((TABS as readonly string[]).includes(router.route.query.get('tab') ?? '') ? router.route.query.get('tab')! : 'buffer');

  $effect(() => {
    void router.route.query;
    if (tab === 'buffer') syncRangeFromURL();
  });

  let agg = $derived(live.frame?.overview.media_buffer);
  let tc = $derived(live.frame?.overview.transcoding);
</script>

<PageHeader title={t('performance.title')}>
  {#snippet actions()}{#if tab === 'buffer'}<TimeRangePicker />{/if}{/snippet}
</PageHeader>

<div class="mb-4">
  <Tabs
    label={t('performance.title')}
    value={tab}
    onchange={(id) => setQuery({ tab: id, job: null, boot: null, stream: null, source: null, view: null, outcome: null })}
    items={[
      { id: 'buffer', label: t('performance.tab.buffer'), count: agg?.enabled ? agg.active_requests : null },
      { id: 'transcoding', label: t('performance.tab.transcoding'), count: tc?.enabled ? tc.running + tc.queued : null },
      { id: 'subtitles', label: t('performance.tab.subtitles') },
    ]}
  />
</div>

<TabPanel {tab}>
  {#if tab === 'buffer'}<BufferView />{:else if tab === 'transcoding'}<TranscodingView />{:else}<SubtitlesView />{/if}
</TabPanel>
