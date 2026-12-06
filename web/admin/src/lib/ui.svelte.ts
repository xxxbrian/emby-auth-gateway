// App-wide UI state: theme, toasts and the promise-based confirm dialog.

import { ApiError } from './api/client.svelte';
import { t } from './i18n/index.svelte';

export type ThemeChoice = 'system' | 'light' | 'dark';
const THEME_KEY = 'gateway-admin.theme';
const media = window.matchMedia('(prefers-color-scheme: dark)');

function savedTheme(): ThemeChoice {
  try {
    const v = localStorage.getItem(THEME_KEY);
    if (v === 'light' || v === 'dark' || v === 'system') return v;
  } catch {
    // ignore
  }
  return 'dark';
}

export const theme = $state<{ choice: ThemeChoice; resolved: 'light' | 'dark' }>({ choice: savedTheme(), resolved: 'light' });

export function applyTheme() {
  theme.resolved = theme.choice === 'system' ? (media.matches ? 'dark' : 'light') : theme.choice;
  document.documentElement.dataset.theme = theme.resolved;
}

export function setTheme(choice: ThemeChoice) {
  theme.choice = choice;
  try {
    localStorage.setItem(THEME_KEY, choice);
  } catch {
    // ignore
  }
  applyTheme();
}

media.addEventListener('change', () => theme.choice === 'system' && applyTheme());

export interface Toast {
  id: number;
  kind: 'success' | 'error' | 'info';
  title: string;
  detail?: string;
}

export const toasts = $state<{ items: Toast[] }>({ items: [] });
let nextToast = 1;

export function toast(kind: Toast['kind'], title: string, detail?: string) {
  const id = nextToast++;
  toasts.items = [...toasts.items, { id, kind, title, detail }];
  setTimeout(() => dismissToast(id), kind === 'error' ? 8000 : 4000);
}

export function dismissToast(id: number) {
  toasts.items = toasts.items.filter((t) => t.id !== id);
}

export interface ConfirmRequest {
  title: string;
  body?: string;
  confirmLabel: string;
  danger?: boolean;
  resolve: (ok: boolean) => void;
}

export const confirmState = $state<{ request: ConfirmRequest | null }>({ request: null });

export function confirmAction(opts: Omit<ConfirmRequest, 'resolve'>): Promise<boolean> {
  if (confirmState.request) {
    const prev = confirmState.request;
    confirmState.request = null;
    prev.resolve(false);
  }
  return new Promise((resolve) => {
    confirmState.request = { ...opts, resolve };
  });
}

const CONFLICT_CODES = new Set(['policy_conflict', 'rule_conflict', 'endpoint_conflict']);

export function errorText(err: unknown): string {
  if (err instanceof ApiError && err.code && CONFLICT_CODES.has(err.code)) return t('common.conflict');
  if (err instanceof Error) return err.message;
  return String(err);
}
