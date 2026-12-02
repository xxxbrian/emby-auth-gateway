import type { ReauthResponse, Session } from './types';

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

function setSession(session: Session | null) {
  csrf = session?.csrf ?? null;
  if (session) {
    auth.value = { status: 'authenticated', session };
  } else {
    const was = auth.value.status === 'authenticated';
    auth.value = { status: 'anonymous' };
    if (was) sessionListeners.forEach((fn) => fn());
  }
}

async function readJSON(res: Response): Promise<any> {
  if (res.status === 204) return null;
  try {
    return await res.json();
  } catch {
    return null;
  }
}

function errorFrom(res: Response, body: any): ApiError {
  const message = (body && (body.message as string)) || `HTTP ${res.status}`;
  return new ApiError(res.status, message.replace(/\.$/, ''), body?.error, body?.data);
}

export interface RequestOptions extends Omit<RequestInit, 'body'> {
  body?: unknown;
  query?: Record<string, string | number | boolean | null | undefined>;
  reauth?: string;
}

/** Calls /admin/api/v1. Writes carry the CSRF token; any 401 ends the session. */
export async function api<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const method = (opts.method || 'GET').toUpperCase();
  const headers: Record<string, string> = { ...(opts.headers as Record<string, string>) };
  let url = ADMIN_API + path;
  if (opts.query) {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(opts.query)) {
      if (v !== undefined && v !== null && v !== '') q.set(k, String(v));
    }
    const s = q.toString();
    if (s) url += (url.includes('?') ? '&' : '?') + s;
  }
  let body: BodyInit | undefined;
  if (opts.body !== undefined) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(opts.body);
  }
  if (method !== 'GET' && method !== 'HEAD' && csrf) headers['X-CSRF-Token'] = csrf;
  if (opts.reauth) headers['X-Admin-Reauth'] = opts.reauth;
  const res = await fetch(url, { ...opts, method, headers, body, credentials: 'include' });
  const data = await readJSON(res);
  if (res.status === 401) {
    setSession(null);
    throw new ApiError(401, 'Unauthorized', 'unauthorized');
  }
  if (!res.ok) throw errorFrom(res, data);
  return data as T;
}

/**
 * Result of asking the server about the session. Only a definitive 401/403
 * ends it; a network error, 5xx or 429 says nothing about the session.
 */
export type SessionCheck = 'valid' | 'invalid' | 'unknown';

export async function checkSession(): Promise<SessionCheck> {
  let res: Response;
  try {
    res = await fetch(`${ADMIN_API}/session`, { credentials: 'include' });
  } catch {
    return undecided();
  }
  if (res.status === 401 || res.status === 403) {
    setSession(null);
    return 'invalid';
  }
  if (!res.ok) return undecided();
  const data = (await readJSON(res)) as Session | null;
  if (!data) return undecided();
  setSession(data);
  return 'valid';
}

/** Keeps the current session; at startup there is none yet, so show sign-in. */
function undecided(): SessionCheck {
  if (auth.value.status === 'loading') setSession(null);
  return 'unknown';
}

async function exchange(token: string): Promise<Session> {
  const res = await fetch(`${ADMIN_API}/session`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token }),
    credentials: 'include',
  });
  const data = await readJSON(res);
  if (!res.ok) throw errorFrom(res, data);
  setSession(data as Session);
  return data as Session;
}

export type PasswordResult = { kind: 'token'; token: string } | { kind: 'mfa'; mfaId: string };

/** PocketBase superuser password step (may require a second factor). */
export async function passwordStep(identity: string, password: string): Promise<PasswordResult> {
  const res = await fetch(`${PB_AUTH}/auth-with-password`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ identity, password }),
  });
  const data = await readJSON(res);
  if (!res.ok) {
    if (data?.mfaId) return { kind: 'mfa', mfaId: data.mfaId };
    throw errorFrom(res, data);
  }
  if (!data?.token) throw new ApiError(500, 'No token returned');
  return { kind: 'token', token: data.token };
}

export async function requestOtp(email: string): Promise<string> {
  const res = await fetch(`${PB_AUTH}/request-otp`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ email }),
  });
  const data = await readJSON(res);
  if (!res.ok || !data?.otpId) throw errorFrom(res, data);
  return data.otpId as string;
}

export async function otpStep(otpId: string, otp: string, mfaId: string): Promise<string> {
  const res = await fetch(`${PB_AUTH}/auth-with-otp`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ otpId, password: otp, mfaId }),
  });
  const data = await readJSON(res);
  if (!res.ok || !data?.token) throw errorFrom(res, data);
  return data.token as string;
}

/** Exchanges a fresh superuser token for the admin session cookie. */
export const signIn = exchange;

/**
 * Exchanges a fresh superuser token for a single-use reauth ticket. The server
 * swaps the token into the current session in place: the cookie and CSRF
 * token stay the same.
 */
export async function reauthTicket(token: string): Promise<string> {
  const res = await fetch(`${ADMIN_API}/session/reauth`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', ...(csrf ? { 'X-CSRF-Token': csrf } : {}) },
    body: JSON.stringify({ token }),
    credentials: 'include',
  });
  const data = (await readJSON(res)) as ReauthResponse | null;
  if (!res.ok || !data) {
    if (res.status === 401) setSession(null);
    throw errorFrom(res, data);
  }
  // expires_at here is the ticket's, not the session's.
  const current = auth.value.status === 'authenticated' ? auth.value.session : null;
  setSession({ ...(current ?? { expires_at: data.expires_at }), csrf: data.csrf, superuser_id: data.superuser_id, email: data.email });
  refreshListeners.forEach((fn) => fn());
  return data.reauth_ticket;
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
