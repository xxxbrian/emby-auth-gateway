<script lang="ts">
  import { onMount } from 'svelte';
  import { QueryClientProvider } from '@tanstack/svelte-query';
  import { LoaderCircle } from './lib/icons';
  import { auth, checkSession } from './lib/api/client.svelte';
  import { queryClient } from './lib/api/queries';
  import { router } from './lib/router.svelte';
  import { startLive, stopLive } from './lib/live.svelte';
  import { t } from './lib/i18n/index.svelte';
  import Shell from './lib/components/layout/Shell.svelte';
  import MediaSheet from './lib/components/media/MediaSheet.svelte';
  import ToastHost from './lib/components/ui/ToastHost.svelte';
  import ConfirmHost from './lib/components/ui/ConfirmHost.svelte';
  import Login from './pages/Login.svelte';
  import type { Component } from 'svelte';
  import type { RouteName } from './lib/router.svelte';

  // Pages load on demand so the first paint only needs the shell.
  const pages: Record<RouteName, () => Promise<{ default: Component<any> }>> = {
    overview: () => import('./pages/Overview.svelte'),
    playback: () => import('./pages/Playback.svelte'),
    performance: () => import('./pages/Performance.svelte'),
    traffic: () => import('./pages/Traffic.svelte'),
    users: () => import('./pages/Users.svelte'),
    user: () => import('./pages/UserDetail.svelte'),
    system: () => import('./pages/System.svelte'),
    notfound: () => import('./pages/NotFound.svelte'),
  };
  let Page = $state<Component<any> | null>(null);
  let pageName = $state<RouteName | null>(null);
  $effect(() => {
    const name = router.route.name;
    let current = true;
    void pages[name]().then((m) => {
      if (!current) return;
      Page = m.default;
      pageName = name;
    });
    return () => {
      current = false;
    };
  });

  onMount(() => {
    void checkSession();
  });

  let authed = $derived(auth.value.status === 'authenticated');
  $effect(() => {
    if (authed) startLive();
    else stopLive();
  });

  // Scroll to top when the page (not just its query) changes.
  let lastPath = '';
  $effect(() => {
    const p = router.route.path;
    if (p !== lastPath) {
      lastPath = p;
      window.scrollTo({ top: 0 });
    }
  });
</script>

{#if auth.value.status === 'loading'}
  <div class="flex min-h-dvh items-center justify-center text-ink-3" role="status" aria-label={t('common.loading')}>
    <LoaderCircle class="size-5 animate-spin" />
  </div>
{:else if auth.value.status === 'anonymous'}
  <Login />
{:else}
  <QueryClientProvider client={queryClient}>
    <Shell>
      {#key router.route.name === 'user' ? `user:${router.route.params.id}` : router.route.name}
        {#if Page && pageName === router.route.name}
          <Page id={router.route.params.id} />
        {:else}
          <div class="flex justify-center py-24 text-ink-3" role="status" aria-label={t('common.loading')}><LoaderCircle class="size-5 animate-spin" /></div>
        {/if}
      {/key}
    </Shell>
    <MediaSheet />
  </QueryClientProvider>
{/if}
<ToastHost />
<ConfirmHost />
