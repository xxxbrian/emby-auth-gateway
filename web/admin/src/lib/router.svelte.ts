// Hash router. All view state that should survive reloads or be shareable
// (tabs, filters, time range, open detail panels) lives in the hash query.

export type RouteName = 'overview' | 'playback' | 'performance' | 'traffic' | 'users' | 'user' | 'system' | 'notfound';

export interface Route {
  name: RouteName;
  path: string;
  params: Record<string, string>;
  query: URLSearchParams;
}

const patterns: [RouteName, RegExp, string[]][] = [
  ['overview', /^\/$/, []],
  ['playback', /^\/playback$/, []],
  ['performance', /^\/performance$/, []],
  ['traffic', /^\/traffic$/, []],
  ['users', /^\/users$/, []],
  ['user', /^\/users\/([^/]+)$/, ['id']],
  ['system', /^\/system$/, []],
];

/** Old (pre-0.12.6) admin addresses keep working. */
function legacy(path: string, query: URLSearchParams): { path: string; query: URLSearchParams } | null {
  const q = new URLSearchParams(query);
  switch (path) {
    case '/activity': {
      const tab = q.get('tab');
      q.delete('tab');
      if (tab === 'sessions') return { path: '/users', query: withParam(q, 'tab', 'sessions') };
      return { path: '/playback', query: withParam(q, 'tab', 'now') };
    }
    case '/buffer':
      return { path: '/performance', query: withParam(q, 'tab', 'buffer') };
    case '/transcoding':
      return { path: '/performance', query: withParam(q, 'tab', 'transcoding') };
    case '/subtitles':
      return { path: '/performance', query: withParam(q, 'tab', 'subtitles') };
  }
  if (path === '/users' && q.get('user_id')) {
    const id = q.get('user_id')!;
    q.delete('user_id');
    q.delete('user_view');
    return { path: `/users/${encodeURIComponent(id)}`, query: q };
  }
  return null;
}

function withParam(q: URLSearchParams, k: string, v: string) {
  q.set(k, v);
  return q;
}

function parse(hash: string): Route {
  let raw = hash.replace(/^#/, '') || '/';
  if (!raw.startsWith('/')) raw = '/' + raw;
  const [p, qs = ''] = raw.split('?');
  let path = p.length > 1 ? p.replace(/\/+$/, '') : p;
  let query = new URLSearchParams(qs);
  const moved = legacy(path, query);
  if (moved) {
    path = moved.path;
    query = moved.query;
    history.replaceState(history.state, '', `#${path}${query.size ? `?${query}` : ''}`);
  }
  for (const [name, re, keys] of patterns) {
    const m = re.exec(path);
    if (m) {
      const params: Record<string, string> = {};
      keys.forEach((k, i) => (params[k] = decodeURIComponent(m[i + 1])));
      return { name, path, params, query };
    }
  }
  return { name: 'notfound', path, params: {}, query };
}

export const router = $state<{ route: Route }>({ route: parse(location.hash) });

window.addEventListener('hashchange', () => {
  router.route = parse(location.hash);
});

function href(path: string, query?: URLSearchParams | Record<string, string | null | undefined>): string {
  const q = query instanceof URLSearchParams ? new URLSearchParams(query) : new URLSearchParams();
  if (query && !(query instanceof URLSearchParams)) {
    for (const [k, v] of Object.entries(query)) if (v != null && v !== '') q.set(k, v);
  }
  return `#${path}${q.size ? `?${q}` : ''}`;
}

export { href };

export function navigate(path: string, query?: Record<string, string | null | undefined>, opts: { replace?: boolean } = {}) {
  const target = href(path, query);
  if (opts.replace) {
    history.replaceState(history.state, '', target);
    router.route = parse(target);
  } else {
    location.hash = target.slice(1);
  }
}

/** Merges params into the current hash query (null removes a key). */
export function setQuery(patch: Record<string, string | null | undefined>, opts: { replace?: boolean } = { replace: true }) {
  const q = new URLSearchParams(router.route.query);
  for (const [k, v] of Object.entries(patch)) {
    if (v == null || v === '') q.delete(k);
    else q.set(k, v);
  }
  const target = href(router.route.path, q);
  if (target === location.hash) return;
  if (opts.replace) {
    history.replaceState(history.state, '', target);
    router.route = parse(target);
  } else {
    location.hash = target.slice(1);
  }
}

export function queryParam(name: string): string | null {
  return router.route.query.get(name);
}
