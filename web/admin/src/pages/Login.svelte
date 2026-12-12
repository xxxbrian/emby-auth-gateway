<script lang="ts">
  import Notice from '../lib/components/ui/Notice.svelte';
  import { Languages } from '../lib/icons';
  import { ApiError, otpStep, passwordStep, requestOtp, signIn } from '../lib/api/client.svelte';
  import { i18n, setLocale, t } from '../lib/i18n/index.svelte';
  import { toast } from '../lib/ui.svelte';
  import Button from '../lib/components/ui/Button.svelte';

  let identity = $state('');
  let password = $state('');
  let otp = $state('');
  let mfaId = $state<string | null>(null);
  let otpId = $state<string | null>(null);
  let hint = $state('');
  let error = $state('');
  let busy = $state(false);

  function message(err: unknown): string {
    if (err instanceof ApiError && err.status === 429) return t('login.rate_limited');
    if (err instanceof ApiError && err.status === 400) return t('login.invalid');
    return err instanceof Error ? err.message : String(err);
  }

  async function sendOtp() {
    if (!identity.includes('@')) {
      hint = t('login.otp_manual');
      return;
    }
    try {
      otpId = await requestOtp(identity);
      hint = t('login.otp_sent', { email: identity });
    } catch (err) {
      hint = message(err);
    }
  }

  async function submitPassword(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    error = '';
    try {
      const res = await passwordStep(identity.trim(), password);
      if (res.kind === 'mfa') {
        mfaId = res.mfaId;
        await sendOtp();
      } else {
        await signIn(res.token);
      }
    } catch (err) {
      error = message(err);
    } finally {
      busy = false;
    }
  }

  async function submitOtp(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    error = '';
    try {
      if (!otpId) await sendOtp();
      if (!otpId) throw new Error(t('login.otp_missing'));
      await signIn(await otpStep(otpId, otp.trim(), mfaId!));
    } catch (err) {
      error = message(err);
    } finally {
      busy = false;
    }
  }

  function back() {
    mfaId = otpId = null;
    otp = hint = error = '';
  }

  async function toggleLocale() {
    const ok = await setLocale(i18n.locale === 'zh' ? 'en' : 'zh');
    if (!ok) toast('error', t('prefs.language_failed'));
  }
</script>

<div class="flex min-h-dvh flex-col items-center justify-center px-4 py-10">
  <div class="w-full max-w-xs">
    <p class="mb-10 text-center text-[17px] font-semibold tracking-tight text-ink">Gateway</p>
    <h1 class="mb-6 text-lg font-medium">{mfaId ? t('login.mfa_title') : t('login.title')}</h1>
    <div>
      {#if !mfaId}
        <form class="space-y-4" onsubmit={submitPassword}>
          <div>
            <label class="label" for="identity">{t('login.email')}</label>
            <input id="identity" class="field" type="text" autocomplete="username" required bind:value={identity} />
          </div>
          <div>
            <label class="label" for="password">{t('login.password')}</label>
            <input id="password" class="field" type="password" autocomplete="current-password" required bind:value={password} />
          </div>
          {#if error}<Notice tone="critical" size="sm" testid="login-error">{error}</Notice>{/if}
          <Button type="submit" variant="primary" class="w-full" loading={busy}>{t('login.submit')}</Button>
        </form>
      {:else}
        <form class="space-y-4" onsubmit={submitOtp}>
          <div>
            <label class="label" for="otp">{t('login.otp')}</label>
            <input id="otp" class="field mono-num tracking-widest" inputmode="numeric" autocomplete="one-time-code" required bind:value={otp} />
            {#if hint}<p class="hint">{hint}</p>{/if}
          </div>
          {#if error}<Notice tone="critical" size="sm" testid="login-error">{error}</Notice>{/if}
          <Button type="submit" variant="primary" class="w-full" loading={busy}>{t('login.verify')}</Button>
          <div class="flex justify-between text-xs">
            <button type="button" class="link" onclick={back}>{t('common.back')}</button>
            <button type="button" class="link" onclick={sendOtp}>{t('login.resend')}</button>
          </div>
        </form>
      {/if}
    </div>
    <div class="mt-6 flex justify-center">
      <button type="button" class="inline-flex items-center gap-1.5 text-xs text-ink-3 hover:text-ink disabled:opacity-50" disabled={i18n.loading} onclick={() => void toggleLocale()}>
        <Languages class="size-3.5" />{i18n.locale === 'zh' ? 'English' : '中文'}
      </button>
    </div>
  </div>
</div>
