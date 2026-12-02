<script lang="ts">
  // Re-enter the admin password (and email OTP when MFA is on) to obtain a
  // single-use ticket for a sensitive change. The server spends the ticket
  // only when the change goes through, so a refused attempt (for example
  // active media, then "force" ticked) retries with the same ticket instead
  // of asking for the password again.
  import FormModal from '../../lib/components/ui/FormModal.svelte';
  import { ApiError, currentEmail, otpStep, passwordStep, reauthTicket, requestOtp } from '../../lib/api/client.svelte';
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
  // Server tickets live 5 minutes; stop reusing one a little earlier.
  const TICKET_REUSE_MS = 4 * 60_000;
  let held = $state<{ ticket: string; until: number } | null>(null);
  // While a ticket is held the password step is hidden.
  let reuse = $derived(!!held);

  $effect(() => {
    if (open) {
      password = otp = error = '';
      mfaId = otpId = null;
      held = null;
    }
  });

  async function spend(ticket: string) {
    try {
      await onticket(ticket);
      held = null;
    } catch (err) {
      // 403: the ticket is gone or expired; ask for the password again.
      if (err instanceof ApiError && err.status === 403) held = null;
      throw err;
    }
  }

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    error = '';
    try {
      if (held) {
        if (Date.now() < held.until) {
          await spend(held.ticket);
          return;
        }
        // Too old to reuse: show the password step again.
        held = null;
        return;
      }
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
      held = { ticket, until: Date.now() + TICKET_REUSE_MS };
      password = otp = '';
      mfaId = otpId = null;
      await spend(ticket);
    } catch (err) {
      error = errorText(err);
    } finally {
      busy = false;
    }
  }
</script>

<FormModal {open} {onclose} {title} {description} id="reauth-form" onsubmit={submit} {busy} {error} submitLabel={mfaId ? t('login.verify') : t('reauth.confirm')} submitVariant="danger">
  <p class="text-sm text-ink-2">{t('reauth.as', { email })}</p>
  {#if reuse}
    <!-- A ticket from this dialog is still valid: no password needed. -->
  {:else if !mfaId}
    <div><label class="label" for="reauth-password">{t('reauth.password')}</label><input id="reauth-password" class="field" type="password" autocomplete="current-password" required bind:value={password} /></div>
  {:else}
    <div>
      <label class="label" for="reauth-otp">{t('reauth.otp')}</label>
      <input id="reauth-otp" class="field num tracking-widest" inputmode="numeric" autocomplete="one-time-code" required bind:value={otp} />
      <p class="hint">{t('login.otp_sent', { email })}</p>
    </div>
  {/if}
  {#if extra}{@render extra()}{/if}
</FormModal>
