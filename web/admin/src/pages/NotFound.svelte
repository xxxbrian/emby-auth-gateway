<script lang="ts">
  import { t } from '../lib/i18n/index.svelte';
  import Button from '../lib/components/ui/Button.svelte';
</script>

<div class="flex flex-col items-center py-24 text-center">
  <p class="font-mono text-4xl text-ink-3">404</p>
  <h1 class="mt-3 text-[15px] font-medium">{t('notfound.title')}</h1>
  <p class="mt-1 text-sm text-ink-3">{t('notfound.body')}</p>
  <div class="mt-6"><Button href="#/" variant="primary">{t('notfound.home')}</Button></div>
</div>
