<script lang="ts">
  import type { Snippet } from 'svelte';
  import { DropdownMenu } from 'bits-ui';
  import { Languages, LogOut, Monitor, Moon, Sun, Database } from '../../icons';
  import { NAV } from './nav';
  import { href, router } from '../../router.svelte';
  import { i18n, setLocale, t } from '../../i18n/index.svelte';
  import { live } from '../../live.svelte';
  import { setTheme, theme, toast, type ThemeChoice } from '../../ui.svelte';
  import { currentEmail, signOut } from '../../api/client.svelte';
  import StatusDot from '../ui/StatusDot.svelte';
  import type { Tone } from '../ui/Badge.svelte';

  let { children }: { children: Snippet } = $props();

  const themeIcons = { system: Monitor, light: Sun, dark: Moon };
  let ThemeIcon = $derived(themeIcons[theme.choice]);
  let liveTone = $derived<Tone>(live.status === 'open' ? 'good' : live.status === 'reconnecting' ? 'warning' : 'neutral');
  let liveLabel = $derived(live.status === 'open' ? t('live.connected') : live.status === 'reconnecting' ? t('live.reconnecting') : live.status === 'connecting' ? t('live.connecting') : t('live.paused'));
  let email = $derived(currentEmail());

  async function toggleLocale() {
    const ok = await setLocale(i18n.locale === 'zh' ? 'en' : 'zh');
    if (!ok) toast('error', t('prefs.language_failed'));
  }
</script>

<div class="min-h-dvh lg:pl-60">
  <!-- Desktop sidebar -->
  <aside class="fixed inset-y-0 left-0 z-30 hidden w-60 flex-col border-r border-line bg-surface lg:flex">
    <a href="#/" class="flex h-12 items-center border-b border-line px-5 text-[15px] font-semibold tracking-tight text-ink">Gateway</a>
    <nav class="flex-1 py-3" aria-label={t('nav.label')}>
      {#each NAV as item (item.path)}
        {@const active = item.match.includes(router.route.name)}
        <a
          href={href(item.path)}
          aria-current={active ? 'page' : undefined}
          class="flex h-9 items-center gap-3 border-l-2 px-5 text-[13px] transition-colors {active ? 'border-ink bg-hover text-ink' : 'border-transparent text-ink-3 hover:text-ink'}"
        >
          <item.icon class="size-4" />{t(item.label)}
        </a>
      {/each}
    </nav>
    <div class="border-t border-line py-2">
      <a href="/_/" target="_blank" rel="noopener" class="flex h-8 items-center gap-3 px-5 text-xs text-ink-3 hover:text-ink">
        <Database class="size-3.5" />{t('nav.pocketbase')}
      </a>
    </div>
  </aside>

  <!-- Top bar -->
  <header class="sticky top-0 z-20 flex h-12 items-center gap-1 border-b border-line bg-page/90 px-4 backdrop-blur sm:px-6">
    <a href="#/" class="text-[15px] font-semibold tracking-tight text-ink lg:hidden">Gateway</a>
    <div class="flex-1"></div>
    <span class="mr-2 hidden items-center gap-2 font-mono text-[11px] tracking-wider text-ink-3 uppercase sm:inline-flex" title={liveLabel}>
      <StatusDot tone={liveTone} pulse={live.status === 'open'} />{liveLabel}
    </span>
    <button
      type="button"
      class="inline-flex h-8 items-center gap-1.5 px-2 font-mono text-[11px] text-ink-3 hover:bg-hover hover:text-ink disabled:opacity-50"
      disabled={i18n.loading}
      onclick={() => void toggleLocale()}
      aria-label={t('prefs.language')}
    >
      <Languages class="size-3.5" />{i18n.locale === 'zh' ? 'EN' : '中文'}
    </button>
    <DropdownMenu.Root>
      <DropdownMenu.Trigger class="inline-flex size-8 items-center justify-center text-ink-3 hover:bg-hover hover:text-ink" aria-label={t('prefs.theme')}>
        <ThemeIcon class="size-4" />
      </DropdownMenu.Trigger>
      <DropdownMenu.Portal>
        <DropdownMenu.Content align="end" sideOffset={6} class="z-50 min-w-36 border border-line-strong bg-surface py-1">
          {#each ['system', 'light', 'dark'] as choice (choice)}
            {@const Icon = themeIcons[choice as ThemeChoice]}
            <DropdownMenu.Item
              class="flex h-8 cursor-pointer items-center gap-2 px-3 text-[13px] outline-none data-highlighted:bg-hover {theme.choice === choice ? 'text-ink' : 'text-ink-2'}"
              onSelect={() => setTheme(choice as ThemeChoice)}
            >
              <Icon class="size-4" />{t(`prefs.theme.${choice}` as 'prefs.theme.system')}
            </DropdownMenu.Item>
          {/each}
        </DropdownMenu.Content>
      </DropdownMenu.Portal>
    </DropdownMenu.Root>
    <DropdownMenu.Root>
      <DropdownMenu.Trigger class="ml-1 inline-flex size-7 items-center justify-center border border-line-strong font-mono text-[11px] text-ink-2 uppercase hover:text-ink" aria-label={t('prefs.account')}>
        {email.slice(0, 1) || 'A'}
      </DropdownMenu.Trigger>
      <DropdownMenu.Portal>
        <DropdownMenu.Content align="end" sideOffset={6} class="z-50 min-w-52 border border-line-strong bg-surface py-1">
          <div class="px-3 py-1.5 text-xs text-ink-3">{t('prefs.signed_in_as')}<span class="block truncate text-[13px] text-ink">{email}</span></div>
          <DropdownMenu.Separator class="my-1 h-px bg-line" />
          <DropdownMenu.Item class="flex h-8 cursor-pointer items-center gap-2 px-3 text-[13px] outline-none data-highlighted:bg-hover" onSelect={() => window.open('/_/', '_blank', 'noopener')}>
            <Database class="size-4" />{t('nav.pocketbase')}
          </DropdownMenu.Item>
          <DropdownMenu.Item class="flex h-8 cursor-pointer items-center gap-2 px-3 text-[13px] text-critical-ink outline-none data-highlighted:bg-hover" onSelect={() => signOut()}>
            <LogOut class="size-4" />{t('prefs.sign_out')}
          </DropdownMenu.Item>
        </DropdownMenu.Content>
      </DropdownMenu.Portal>
    </DropdownMenu.Root>
  </header>

  <main id="main" class="mx-auto w-full max-w-[1400px] px-4 pt-6 pb-[calc(5.5rem+env(safe-area-inset-bottom))] sm:px-6 lg:pb-10">
    {@render children()}
  </main>

  <!-- Mobile tab bar -->
  <nav class="fixed inset-x-0 bottom-0 z-30 border-t border-line bg-page/95 pb-[env(safe-area-inset-bottom)] backdrop-blur lg:hidden" aria-label={t('nav.label')}>
    <div class="grid grid-cols-6">
      {#each NAV as item (item.path)}
        {@const active = item.match.includes(router.route.name)}
        <a href={href(item.path)} aria-current={active ? 'page' : undefined} class="flex h-14 flex-col items-center justify-center gap-1 text-[10px] {active ? 'text-ink' : 'text-ink-3'}">
          <item.icon class="size-5" /><span class="max-w-full truncate px-0.5">{t(item.label)}</span>
        </a>
      {/each}
    </div>
  </nav>
</div>
