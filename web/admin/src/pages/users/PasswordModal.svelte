<script lang="ts">
  import Modal from '../../lib/components/ui/Modal.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import { api } from '../../lib/api/client.svelte';
  import { queryClient } from '../../lib/api/queries';
  import type { User } from '../../lib/api/types';
  import { errorText, toast } from '../../lib/ui.svelte';
  import { t } from '../../lib/i18n/index.svelte';

  let { user, onclose }: { user: User | null; onclose: () => void } = $props();
  let password = $state('');
  let confirm = $state('');
  let error = $state('');
  let busy = $state(false);

  $effect(() => {
    if (user) password = confirm = error = '';
  });

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    if (password.length < 8) return (error = t('users.password_short'));
    if (password !== confirm) return (error = t('users.password_mismatch'));
    busy = true;
    error = '';
    try {
      await api(`/users/${encodeURIComponent(user!.id)}/password`, { method: 'POST', body: { password } });
      toast('success', t('users.password_done', { name: user!.username }));
      void queryClient.invalidateQueries({ queryKey: ['sessions'] });
      onclose();
    } catch (err) {
      error = errorText(err);
    } finally {
      busy = false;
    }
  }
</script>

<Modal open={!!user} {onclose} title={t('users.password_title', { name: user?.username ?? '' })} description={t('users.password_body')}>
  <form id="pwd-form" class="space-y-4" onsubmit={submit}>
    <div><label class="label" for="new_pwd">{t('users.new_password')}</label><input id="new_pwd" class="field" type="password" autocomplete="new-password" minlength="8" required bind:value={password} /></div>
    <div><label class="label" for="new_pwd2">{t('users.confirm_password')}</label><input id="new_pwd2" class="field" type="password" autocomplete="new-password" required bind:value={confirm} /></div>
    {#if error}<p class="border-l-2 border-critical py-0.5 pl-3 text-[13px] text-critical-ink" role="alert">{error}</p>{/if}
  </form>
  {#snippet footer()}
    <Button onclick={onclose}>{t('common.cancel')}</Button>
    <Button variant="primary" type="submit" form="pwd-form" loading={busy}>{t('users.set_password')}</Button>
  {/snippet}
</Modal>
