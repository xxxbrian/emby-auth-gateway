import { en, type MessageKey } from './en';

export type Locale = 'en' | 'zh';
export type { MessageKey };

const STORAGE_KEY = 'gateway-admin.locale';

function readStoredLocale(): Locale | null {
  try {
    const saved = localStorage.getItem(STORAGE_KEY);
    if (saved === 'en' || saved === 'zh') return saved;
  } catch {
    // storage unavailable
  }
  return null;
}

function detect(): Locale {
  return readStoredLocale() ?? (navigator.language?.toLowerCase().startsWith('zh') ? 'zh' : 'en');
}

const initialLocale = detect();
let zhDict = $state<Record<MessageKey, string> | null>(null);
let zhPromise: Promise<Record<MessageKey, string> | null> | null = null;
let loadSeq = 0;

/** Active locale (`locale`) and loaded Chinese status; falls back to English if zh fails to load. */
export const i18n = $state<{ locale: Locale; loading: boolean; error: boolean }>({
  locale: initialLocale === 'zh' ? 'en' : initialLocale,
  loading: false,
  error: false,
});

function loadZh(): Promise<Record<MessageKey, string> | null> {
  if (zhDict) return Promise.resolve(zhDict);
  if (!zhPromise) {
    zhPromise = import('./zh')
      .then((m) => {
        zhDict = m.zh;
        return m.zh;
      })
      .catch(() => {
        zhPromise = null;
        return null;
      });
  }
  return zhPromise;
}

function persistLocale(locale: Locale) {
  try {
    localStorage.setItem(STORAGE_KEY, locale);
  } catch {
    // ignore
  }
}

export async function setLocale(locale: Locale, opts: { persist?: boolean } = {}): Promise<boolean> {
  const persist = opts.persist ?? true;
  const seq = ++loadSeq;
  if (locale === 'en') {
    i18n.locale = 'en';
    i18n.loading = false;
    i18n.error = false;
    if (persist) persistLocale('en');
    applyLocale();
    return true;
  }
  if (zhDict) {
    i18n.locale = 'zh';
    i18n.loading = false;
    i18n.error = false;
    if (persist) persistLocale('zh');
    applyLocale();
    return true;
  }
  i18n.loading = true;
  i18n.error = false;
  const loaded = await loadZh();
  if (seq !== loadSeq) return false;
  i18n.loading = false;
  if (!loaded) {
    i18n.locale = 'en';
    i18n.error = true;
    applyLocale();
    return false;
  }
  i18n.locale = 'zh';
  i18n.error = false;
  if (persist) persistLocale('zh');
  applyLocale();
  return true;
}

export function initLocale(): Promise<boolean> {
  applyLocale();
  if (initialLocale === 'zh') return setLocale('zh', { persist: false });
  return Promise.resolve(true);
}

export function applyLocale() {
  document.documentElement.lang = i18n.locale === 'zh' ? 'zh-CN' : 'en';
}

function activeDictionary(): Record<MessageKey, string> {
  return i18n.locale === 'zh' && zhDict ? zhDict : en;
}

/** Translates key, replacing {name} placeholders. Reactive on locale. */
export function t(key: MessageKey, vars?: Record<string, string | number>): string {
  let text = activeDictionary()[key] ?? en[key] ?? key;
  if (vars) {
    for (const [k, v] of Object.entries(vars)) text = text.replaceAll(`{${k}}`, String(v));
  }
  return text;
}

/** Translates a dynamic key, falling back to the given text when unknown. */
export function tx(key: string, fallback: string): string {
  const dict = activeDictionary() as Record<string, string>;
  return dict[key] ?? (en as Record<string, string>)[key] ?? fallback;
}

export function intlLocale(): string {
  return i18n.locale === 'zh' ? 'zh-CN' : 'en-US';
}
