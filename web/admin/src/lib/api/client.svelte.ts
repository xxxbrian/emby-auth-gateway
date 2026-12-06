import type { ReauthResponse, Session } from './types';
import { t } from '../i18n/index.svelte';

const ADMIN_API = '/admin/api/v1';
const PB_AUTH = '/api/collections/_superusers';

/** Structured API error carrying HTTP status and the backend error code. */
export class ApiError extends Error {
  constructor(
    readonly status: number,
    message: string,
    readonly code?: string,
    readonly data?: Record<string, { message?: string }>,
  ) {
    super(message);
    this.name = 'ApiError';
  }
}

type AuthState = { status: 'loading' } | { status: 'anonymous' } | { status: 'authenticated'; session: Session };

/** Session state. The CSRF token lives in memory only; nothing is persisted. */
export const auth = $state<{ value: AuthState }>({ value: { status: 'loading' } });
let csrf: string | null = null;
const sessionListeners = new Set<() => void>();
const refreshListeners = new Set<() => void>();

export function onSessionEnd(fn: () => void): () => void {
  sessionListeners.add(fn);
  return () => sessionListeners.delete(fn);
}

/** Runs after a reauth refreshed the session's token in place. */
export function onSessionRefresh(fn: () => void): () => void {
  refreshListeners.add(fn);
  return () => refreshListeners.delete(fn);
}

/**
 * Tags async work with the session that started it. The server issues a
 * distinct CSRF per session and retains it during in-place reauth, so the
 * value identifies the session: a late 401 can never end a newer login.
 */
export function sessionTag(): string | null {
  return csrf;
}

function isSessionShape(data: unknown): data is Session {
  if (!data || typeof data !== 'object') return false;
  const s = data as Partial<Session>;
  return typeof s.csrf === 'string' && typeof s.superuser_id === 'string' && typeof s.email === 'string';
}

/** A response body the caller cannot use as its expected shape. */
function invalidResponse(kind: 'empty' | 'non_json' | 'unreadable' | 'null' | 'fields', status: number): ApiError {
  return new ApiError(status, t(`api.response_${kind}`, { status }), 'invalid_response');
}

/** Installs session state; ending or replacing it retires session-owned listeners. */
function setSession(session: Session | null) {
  const prevCsrf = csrf;
  csrf = session?.csrf ?? null;
  const retire = session ? prevCsrf !== null && session.csrf !== prevCsrf : prevCsrf !== null;
  if (session) {
    auth.value = { status: 'authenticated', session };
  } else {
    auth.value = { status: 'anonymous' };
  }
  if (retire) sessionListeners.forEach((fn) => fn());
}

/**
 * Reads a JSON body at the client boundary: strict callers (the default)
 * reject empty, null, unreadable or non-JSON bodies as typed response
 * errors; error-envelope reads degrade to null, `allowEmpty` opts into null.
 */
async function readJSON(res: Response, { allowEmpty = false, strict = res.ok }: { allowEmpty?: boolean; strict?: boolean } = {}): Promise<any> {
  if (res.status === 204 || res.status === 205) {
    if (allowEmpty || !strict) return null;
    throw invalidResponse('empty', res.status);
  }
  let text: string;
  try {
    text = await res.text();
  } catch {
    if (!strict) return null;
    throw invalidResponse('unreadable', res.status);
  }
  if (!text.trim()) {
    if (allowEmpty || !strict) return null;
    throw invalidResponse('empty', res.status);
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    if (!strict) return null;
    throw invalidResponse('non_json', res.status);
  }
  if (parsed === null && strict && !allowEmpty) throw invalidResponse('null', res.status);
  return parsed;
}

/** Builds an error from the shared envelope, tolerating malformed bodies. */
function errorFrom(res: Response, body: any): ApiError {
  const fallback = `HTTP ${res.status}`;
  if (!body || typeof body !== 'object') return new ApiError(res.status, fallback);
  const raw = typeof body.message === 'string' && body.message ? body.message : fallback;
  const code = typeof body.error === 'string' && body.error ? body.error : undefined;
  const data = body.data && typeof body.data === 'object' ? body.data : undefined;
  return new ApiError(res.status, raw.replace(/\.$/, ''), code, data);
}

export interface RequestOptions extends Omit<RequestInit, 'body'> {
  body?: unknown;
  query?: Record<string, string | number | boolean | null | undefined>;
  reauth?: string;
  allowEmpty?: boolean;
}

/**
 * Calls /admin/api/v1. Writes carry the CSRF token; a 401 ends the session
 * that sent the request. The result type is the contract: endpoints whose
 * body may be absent must opt in with `allowEmpty` and receive `T | null`.
 */
export function api<T>(path: string, opts: RequestOptions & { allowEmpty: true }): Promise<T | null>;
export function api<T>(path: string, opts?: RequestOptions): Promise<T>;
export async function api<T>(path: string, opts: RequestOptions = {}): Promise<T | null> {
  const { body: payload, query, reauth, allowEmpty, headers: rawHeaders, method: rawMethod, ...rest } = opts;
  const method = (rawMethod || 'GET').toUpperCase();
  const headers: Record<string, string> = { ...(rawHeaders as Record<string, string>) };
  let url = ADMIN_API + path;
  if (query) {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(query)) {
      if (v !== undefined && v !== null && v !== '') q.set(k, String(v));
    }
    const s = q.toString();
    if (s) url += (url.includes('?') ? '&' : '?') + s;
  }
  let body: BodyInit | undefined;
  if (payload !== undefined) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(payload);
  }
  if (method !== 'GET' && method !== 'HEAD' && csrf) headers['X-CSRF-Token'] = csrf;
  if (reauth) headers['X-Admin-Reauth'] = reauth;
  const tag = sessionTag();
  const res = await fetch(url, { ...rest, method, headers, body, credentials: 'include' });
  if (res.status === 401) {
    const data = await readJSON(res, { strict: false }).catch(() => null);
    // Even an unreadable 401 body ends the session — but only the one that
    // sent this request. A delayed 401 cannot clear a newer login.
    if (sessionTag() === tag) setSession(null);
    const err = errorFrom(res, data ?? { message: 'Unauthorized' });
    throw new ApiError(err.status, err.message, err.code ?? 'unauthorized', err.data);
  }
  if (!res.ok) {
    const data = await readJSON(res, { strict: false }).catch(() => null);
    throw errorFrom(res, data);
  }
  return (await readJSON(res, { allowEmpty })) as T | null;
}

/** Only a definitive 401/403 ends the session; network errors, 5xx and 429 say nothing. */
export type SessionCheck = 'valid' | 'invalid' | 'unknown';

export async function checkSession(): Promise<SessionCheck> {
  const tag = sessionTag();
  let res: Response;
  try {
    res = await fetch(`${ADMIN_API}/session`, { credentials: 'include' });
  } catch {
    return undecided();
  }
  if (res.status === 401 || res.status === 403) {
    if (sessionTag() === tag) setSession(null);
    return 'invalid';
  }
  if (!res.ok) return undecided();
  try {
    const data = (await readJSON(res)) as Session | null;
    if (!isSessionShape(data) || sessionTag() !== tag) return undecided();
    setSession(data);
    return 'valid';
  } catch {
    return undecided();
  }
}

/** Keeps the current session; at startup there is none yet, so show sign-in. */
function undecided(): SessionCheck {
  if (auth.value.status === 'loading') setSession(null);
  return 'unknown';
}

async function postJSON(url: string, body: unknown, opts: { credentials?: RequestCredentials; headers?: Record<string, string> } = {}): Promise<{ res: Response; data: any }> {
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', ...opts.headers },
    body: JSON.stringify(body),
    credentials: opts.credentials,
  });
  const data = await readJSON(res, { strict: res.ok });
  return { res, data };
}

async function exchange(token: string): Promise<Session> {
  const { res, data } = await postJSON(`${ADMIN_API}/session`, { token }, { credentials: 'include' });
  if (!res.ok) throw errorFrom(res, data);
  if (!isSessionShape(data)) throw invalidResponse('fields', res.status);
  // The exchange itself rotated the cookie: its answer is the current
  // session regardless of what was in flight before it.
  setSession(data);
  return data;
}

export type PasswordResult = { kind: 'token'; token: string } | { kind: 'mfa'; mfaId: string };

/** PocketBase superuser password step (may require a second factor). */
export async function passwordStep(identity: string, password: string): Promise<PasswordResult> {
  const { res, data } = await postJSON(`${PB_AUTH}/auth-with-password`, { identity, password });
  if (!res.ok) {
    if (data && typeof data.mfaId === 'string' && data.mfaId) return { kind: 'mfa', mfaId: data.mfaId };
    throw errorFrom(res, data);
  }
  if (!data || typeof data.token !== 'string' || !data.token) throw invalidResponse('fields', res.status);
  return { kind: 'token', token: data.token };
}

export async function requestOtp(email: string): Promise<string> {
  const { res, data } = await postJSON(`${PB_AUTH}/request-otp`, { email });
  if (!res.ok) throw errorFrom(res, data);
  if (!data || typeof data.otpId !== 'string' || !data.otpId) throw invalidResponse('fields', res.status);
  return data.otpId;
}

export async function otpStep(otpId: string, otp: string, mfaId: string): Promise<string> {
  const { res, data } = await postJSON(`${PB_AUTH}/auth-with-otp`, { otpId, password: otp, mfaId });
  if (!res.ok) throw errorFrom(res, data);
  if (!data || typeof data.token !== 'string' || !data.token) throw invalidResponse('fields', res.status);
  return data.token;
}

/** Exchanges a fresh superuser token for the admin session cookie. */
export const signIn = exchange;

/**
 * Exchanges a fresh superuser token for a single-use reauth ticket; the
 * server swaps it into the current session in place, cookie and CSRF unchanged.
 */
export async function reauthTicket(token: string): Promise<string> {
  const tag = sessionTag();
  const { res, data } = await postJSON(`${ADMIN_API}/session/reauth`, { token }, {
    credentials: 'include',
    headers: csrf ? { 'X-CSRF-Token': csrf } : undefined,
  });
  if (!res.ok) {
    if (res.status === 401 && sessionTag() === tag) setSession(null);
    throw errorFrom(res, data);
  }
  const body = data as ReauthResponse | null;
  if (!isSessionShape(body) || typeof body.reauth_ticket !== 'string' || !body.reauth_ticket) throw invalidResponse('fields', res.status);
  if (sessionTag() !== tag) {
    // The session changed while the ticket was minted; adopting the old
    // session's identity would corrupt the new one.
    throw invalidResponse('fields', res.status);
  }
  // expires_at here is the ticket's, not the session's.
  const current = auth.value.status === 'authenticated' ? auth.value.session : null;
  setSession({ ...(current ?? { expires_at: body.expires_at }), csrf: body.csrf, superuser_id: body.superuser_id, email: body.email });
  refreshListeners.forEach((fn) => fn());
  return body.reauth_ticket;
}

export async function signOut(): Promise<void> {
  try {
    await fetch(`${ADMIN_API}/session/logout`, {
      method: 'POST',
      credentials: 'include',
      headers: csrf ? { 'X-CSRF-Token': csrf } : {},
    });
  } catch {
    // best effort
  }
  setSession(null);
}

export function currentEmail(): string {
  return auth.value.status === 'authenticated' ? auth.value.session.email || auth.value.session.superuser_id : '';
}
