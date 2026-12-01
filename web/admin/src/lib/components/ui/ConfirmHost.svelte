<script lang="ts">
  import Modal from './Modal.svelte';
  import Button from './Button.svelte';
  import { confirmState } from '../../ui.svelte';
  import { t } from '../../i18n/index.svelte';

  function finish(ok: boolean) {
    const req = confirmState.request;
    confirmState.request = null;
    req?.resolve(ok);
  }
</script>

{#if confirmState.request}
  {@const req = confirmState.request}
  <Modal open={true} onclose={() => finish(false)} title={req.title} description={req.body} size="sm">
    {#snippet footer()}
      <Button onclick={() => finish(false)}>{t('common.cancel')}</Button>
      <Button variant={req.danger ? 'danger' : 'primary'} onclick={() => finish(true)}>{req.confirmLabel}</Button>
    {/snippet}
  </Modal>
{/if}
