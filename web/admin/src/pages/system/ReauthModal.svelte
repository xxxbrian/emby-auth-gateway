<script lang="ts">
  // Re-enter the admin password (and email OTP when MFA is on) to obtain a
  // single-use ticket for a sensitive change.
  import Modal from '../../lib/components/ui/Modal.svelte';
  import Button from '../../lib/components/ui/Button.svelte';
  import { currentEmail, otpStep, passwordStep, reauthTicket, requestOtp } from '../../lib/api/client.svelte';
  import { errorText } from '../../lib/ui.svelte';
  import { t } from '../../lib/i18n/index.svelte';
  import type { Snippet } from 'svelte';

  let { open, onclose, onticket, title, description, extra }: { open: boolean; onclose: () => void; onticket: (ticket: string) => Promise<void> | void; title: string; description: string; extra?: Snippet } = $props();

  let password = $state('');
  let otp = $state('');
  let mfaId = $state<string | null>(null);
  let otpId = $state<string | null>(null);
  let error = $state('');
  let busy = $state(false);
  let email = $derived(currentEmail());

  $effect(() => {
    if (open) {
      password = otp = error = '';
      mfaId = otpId = null;
    }
  });

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    error = '';
    try {
      let token: string;
      if (!mfaId) {
        const res = await passwordStep(email, password);
        if (res.kind === 'mfa') {
          mfaId = res.mfaId;
          otpId = await requestOtp(email);
          busy = false;
          return;
        }
        token = res.token;
      } else {
        token = await otpStep(otpId!, otp.trim(), mfaId);
      }
      const ticket = await reauthTicket(token);
      await onticket(ticket);
    } catch (err) {
      error = errorText(err);
    } finally {
      busy = false;
    }
  }
</script>

<Modal {open} {onclose} {title} {description}>
  <form id="reauth-form" class="space-y-4" onsubmit={submit}>
    <p class="text-sm text-ink-2">{t('reauth.as', { email })}</p>
    {#if !mfaId}
      <div><label class="label" for="reauth-password">{t('reauth.password')}</label><input id="reauth-password" class="field" type="password" autocomplete="current-password" required bind:value={password} /></div>
    {:else}
      <div>
        <label class="label" for="reauth-otp">{t('reauth.otp')}</label>
        <input id="reauth-otp" class="field num tracking-widest" inputmode="numeric" autocomplete="one-time-code" required bind:value={otp} />
        <p class="hint">{t('login.otp_sent', { email })}</p>
      </div>
    {/if}
    {#if extra}{@render extra()}{/if}
    {#if error}<p class="border-l-2 border-critical py-0.5 pl-3 text-[13px] text-critical-ink" role="alert">{error}</p>{/if}
  </form>
  {#snippet footer()}
    <Button onclick={onclose}>{t('common.cancel')}</Button>
    <Button variant="danger" type="submit" form="reauth-form" loading={busy}>{mfaId ? t('login.verify') : t('reauth.confirm')}</Button>
  {/snippet}
</Modal>
