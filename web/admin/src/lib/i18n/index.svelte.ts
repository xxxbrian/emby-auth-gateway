import { en, type MessageKey } from './en';
import { zh } from './zh';

export type Locale = 'en' | 'zh';
export type { MessageKey };

const dictionaries: Record<Locale, Record<MessageKey, string>> = { en, zh };
const STORAGE_KEY = 'gateway-admin.locale';

function detect(): Locale {
  try {
    const saved = localStorage.getItem(STORAGE_KEY);
    if (saved === 'en' || saved === 'zh') return saved;
  } catch {
    // storage unavailable
  }
  return navigator.language?.toLowerCase().startsWith('zh') ? 'zh' : 'en';
}

export const i18n = $state<{ locale: Locale }>({ locale: detect() });

export function setLocale(locale: Locale) {
  i18n.locale = locale;
  try {
    localStorage.setItem(STORAGE_KEY, locale);
  } catch {
    // ignore
  }
  applyLocale();
}

export function applyLocale() {
  document.documentElement.lang = i18n.locale === 'zh' ? 'zh-CN' : 'en';
}

/** Translates key, replacing {name} placeholders. Reactive on locale. */
export function t(key: MessageKey, vars?: Record<string, string | number>): string {
  let text = dictionaries[i18n.locale][key] ?? en[key] ?? key;
  if (vars) {
    for (const [k, v] of Object.entries(vars)) text = text.replaceAll(`{${k}}`, String(v));
  }
  return text;
}

/** Translates a dynamic key, falling back to the given text when unknown. */
export function tx(key: string, fallback: string): string {
  const dict = dictionaries[i18n.locale] as Record<string, string>;
  return dict[key] ?? (en as Record<string, string>)[key] ?? fallback;
}

export function intlLocale(): string {
  return i18n.locale === 'zh' ? 'zh-CN' : 'en-US';
}
