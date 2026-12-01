import { api } from '../../lib/api/client.svelte';
import { queryClient } from '../../lib/api/queries';
import type { User } from '../../lib/api/types';
import { confirmAction, errorText, toast } from '../../lib/ui.svelte';
import { t } from '../../lib/i18n/index.svelte';

function refresh() {
  void queryClient.invalidateQueries({ queryKey: ['users'] });
  void queryClient.invalidateQueries({ queryKey: ['sessions'] });
}

export async function toggleUser(user: User) {
  const disabling = user.enabled;
  const ok = await confirmAction({
    title: disabling ? t('users.disable_title', { name: user.username }) : t('users.enable_title', { name: user.username }),
    body: disabling ? t('users.disable_body') : t('users.enable_body'),
    confirmLabel: disabling ? t('users.disable') : t('users.enable'),
    danger: disabling,
  });
  if (!ok) return;
  try {
    await api(`/users/${encodeURIComponent(user.id)}/${disabling ? 'disable' : 'enable'}`, { method: 'POST' });
    toast('success', disabling ? t('users.disabled_done', { name: user.username }) : t('users.enabled_done', { name: user.username }));
  } catch (err) {
    toast('error', t('common.action_failed'), errorText(err));
  } finally {
    refresh();
  }
}

export async function revokeAll(user: User) {
  const ok = await confirmAction({ title: t('users.revoke_all_title', { name: user.username }), body: t('users.revoke_all_body'), confirmLabel: t('users.revoke_all'), danger: true });
  if (!ok) return;
  try {
    const res = await api<{ revoked: number }>(`/users/${encodeURIComponent(user.id)}/sessions/revoke-all`, { method: 'POST' });
    toast('success', t('users.revoked_n', { n: res.revoked }));
  } catch (err) {
    toast('error', t('common.action_failed'), errorText(err));
  } finally {
    refresh();
  }
}

export async function revokeSession(id: string, label: string) {
  const ok = await confirmAction({ title: t('sessions.revoke_title'), body: t('sessions.revoke_body', { label }), confirmLabel: t('sessions.revoke'), danger: true });
  if (!ok) return;
  try {
    await api(`/sessions/${encodeURIComponent(id)}/revoke`, { method: 'POST' });
    toast('success', t('sessions.revoked'));
  } catch (err) {
    toast('error', t('common.action_failed'), errorText(err));
  } finally {
    refresh();
  }
}
