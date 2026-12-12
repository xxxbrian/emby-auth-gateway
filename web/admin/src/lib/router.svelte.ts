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

function parse(hash: string): Route {
  let raw = hash.replace(/^#/, '') || '/';
  if (!raw.startsWith('/')) raw = '/' + raw;
  const qIdx = raw.indexOf('?');
  const p = qIdx >= 0 ? raw.slice(0, qIdx) : raw;
  const qs = qIdx >= 0 ? raw.slice(qIdx + 1) : '';
  const path = p.length > 1 ? p.replace(/\/+$/, '') : p;
  const query = new URLSearchParams(qs);
  for (const [name, re, keys] of patterns) {
    const m = re.exec(path);
    if (m) {
      const params: Record<string, string> = {};
      try {
        keys.forEach((k, i) => (params[k] = decodeURIComponent(m[i + 1])));
      } catch {
        return { name: 'notfound', path, params: {}, query };
      }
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
