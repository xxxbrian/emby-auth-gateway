<script lang="ts">
  import { onMount } from 'svelte';
  import { QueryClientProvider } from '@tanstack/svelte-query';
  import { LoaderCircle, RotateCw } from './lib/icons';
  import { auth, checkSession } from './lib/api/client.svelte';
  import { queryClient } from './lib/api/queries';
  import { router } from './lib/router.svelte';
  import { startLive, stopLive } from './lib/live.svelte';
  import { t } from './lib/i18n/index.svelte';
  import Shell from './lib/components/layout/Shell.svelte';
  import MediaSheet from './lib/components/media/MediaSheet.svelte';
  import Button from './lib/components/ui/Button.svelte';
  import ErrorState from './lib/components/ui/ErrorState.svelte';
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
  let pageError = $state<unknown>(null);
  let pageAttempt = $state(0);
  $effect(() => {
    const name = router.route.name;
    void pageAttempt;
    let current = true;
    pageError = null;
    void pages[name]()
      .then((m) => {
        if (!current) return;
        Page = m.default;
        pageName = name;
      })
      .catch((err: unknown) => {
        if (!current) return;
        Page = null;
        pageName = name;
        pageError = err;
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
        {#if pageError && pageName === router.route.name}
          <div class="mx-auto max-w-lg py-16">
            <ErrorState error={new Error(t('common.page_load_body'))} onretry={() => pageAttempt++} />
            <div class="mt-4 flex justify-end gap-2">
              <Button variant="primary" onclick={() => window.location.reload()}>
                {#snippet icon()}<RotateCw class="size-3.5" />{/snippet}{t('common.reload')}
              </Button>
            </div>
          </div>
        {:else if Page && pageName === router.route.name}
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
