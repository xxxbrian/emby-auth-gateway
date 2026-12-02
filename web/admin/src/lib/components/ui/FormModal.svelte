<script lang="ts">
  import type { Snippet } from 'svelte';
  import Modal from './Modal.svelte';
  import Button from './Button.svelte';
  import Notice from './Notice.svelte';
  import { t } from '../../i18n/index.svelte';

  // A Modal wrapping one form: fields go in the body, an error notice closes
  // the form, and cancel + submit sit in the footer.
  let {
    open,
    onclose,
    title,
    description,
    id,
    onsubmit,
    busy = false,
    error = '',
    submitLabel,
    submitVariant = 'primary',
    formClass = 'space-y-4',
    children,
  }: {
    open: boolean;
    onclose: () => void;
    title: string;
    description?: string;
    id: string;
    onsubmit: (e: SubmitEvent) => void;
    busy?: boolean;
    error?: string;
    submitLabel: string;
    submitVariant?: 'primary' | 'danger';
    formClass?: string;
    children: Snippet;
  } = $props();
</script>

<Modal {open} {onclose} {title} {description}>
  <form {id} class={formClass} {onsubmit}>
    {@render children()}
    {#if error}<Notice tone="critical" size="sm" class="sm:col-span-2">{error}</Notice>{/if}
  </form>
  {#snippet footer()}
    <Button onclick={onclose}>{t('common.cancel')}</Button>
    <Button variant={submitVariant} type="submit" form={id} loading={busy}>{submitLabel}</Button>
  {/snippet}
</Modal>
