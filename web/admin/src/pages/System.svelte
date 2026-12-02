<script lang="ts">
  import PageHeader from '../lib/components/layout/PageHeader.svelte';
  import TabPanel from '../lib/components/ui/TabPanel.svelte';
  import Tabs from '../lib/components/ui/Tabs.svelte';
  import UpstreamView from './system/UpstreamView.svelte';
  import RoutingView from './system/RoutingView.svelte';
  import PoliciesView from './system/PoliciesView.svelte';
  import AboutView from './system/AboutView.svelte';
  import { router, setQuery } from '../lib/router.svelte';
  import { t } from '../lib/i18n/index.svelte';

  const TABS = ['upstream', 'routing', 'policies', 'about'] as const;
  let tab = $derived((TABS as readonly string[]).includes(router.route.query.get('tab') ?? '') ? router.route.query.get('tab')! : 'upstream');
</script>

<PageHeader title={t('system.title')} />

<div class="mb-4">
  <Tabs
    label={t('system.title')}
    value={tab}
    onchange={(id) => setQuery({ tab: id === 'upstream' ? null : id })}
    items={[
      { id: 'upstream', label: t('system.tab.upstream') },
      { id: 'routing', label: t('system.tab.routing') },
      { id: 'policies', label: t('system.tab.policies') },
      { id: 'about', label: t('system.tab.about') },
    ]}
  />
</div>

<TabPanel {tab}>
  {#if tab === 'upstream'}<UpstreamView />{:else if tab === 'routing'}<RoutingView />{:else if tab === 'policies'}<PoliciesView />{:else}<AboutView />{/if}
</TabPanel>
