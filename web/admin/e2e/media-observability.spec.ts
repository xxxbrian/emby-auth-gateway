import { test, expect, type Locator, type Page, type Route } from '@playwright/test';

// Fully mocked admin API: exercises media metadata, live playback, buffer
// diagnostics, playback history and logs without a real Emby server.

const SOURCE = 'catalogue-qa';
const now = Date.now();
const iso = (offsetSec: number) => new Date(now + offsetSec * 1000).toISOString();

const episode = {
  id: 'episode-6',
  source_ref: SOURCE,
  status: 'available',
  type: 'Episode',
  name: 'The Signal',
  series_name: 'Beyond the Horizon',
  season_number: 1,
  episode_number: 6,
  production_year: 2025,
  runtime_ticks: 27_000_000_000,
  image: `/admin/api/v1/media/items/episode-6/images/Primary?size=small&source_ref=${SOURCE}`,
  overview: 'A distress call pulls the crew off course.',
  genres: ['Drama'],
  container: 'mkv',
  media_streams: [{ type: 'Video', codec: 'hevc', width: 1920, height: 1080 }, { type: 'Audio', codec: 'aac', channels: 2 }],
};

// The batch endpoint projects summaries only: detail-only fields (overview,
// genres, container, streams, ratings) are absent even when known.
function summaryOf(item: typeof episode): Partial<typeof episode> {
  const { overview: _o, genres: _g, container: _c, media_streams: _m, ...summary } = item;
  return summary;
}

const aggregate = {
  enabled: true, health: 'warning', health_reasons: ['upstream_stall'], hard_budget_bytes: 256 << 20, allocated_bytes: 8 << 20, owned_bytes: 4 << 20,
  free_bytes: 4 << 20, unallocated_optional_bytes: 248 << 20, private_base_bytes: 65536, queued_bytes: 1 << 20, writing_bytes: 0, active_requests: 2,
  base_only_requests: 0, indebted_requests: 0, request_debt_bytes: 0, buffer_acquire_count: 0, pool_contention_count: 0, consumer_starvation_count: 0,
  upstream_stall_count: 1, downstream_stall_count: 0, close_join_stall_count: 0, warning_streams: 1, critical_streams: 0, completion_drops: 0,
  observed_active_requests: 2, unobserved_active_requests: 0, live_registration_drops: 0, observation_completeness: 'complete',
};

const overview = {
  ts: iso(0), boot_id: 'boot-qa', uptime_sec: 3600,
  upstream: { last_ok_at: iso(-5), last_latency_ms: 120, auth_state: 'healthy', last_auth_at: iso(-60) },
  capacity: { active_playbacks: 1, active_media_transfers: 1, active_sessions: 2, reject_rate_5m: 0, rejects_5m: 0 },
  traffic: { rps: 3.2, mbps_in: 20, mbps_out: 18.5, error_rate_15m: 0.01 },
  reliability: { userdata_write_fail_5m: 0, overlay_fail_5m: 0, telemetry_drops: 0 },
  runtime: { goroutines: 40, heap_bytes: 50 << 20 },
  media_buffer: aggregate,
  transcoding: { enabled: false },
};

const playback = { source_ref: SOURCE, session_id: 's1', user_id: 'user-a', username: 'alice', device: 'Apple TV', item_id: 'episode-6', item_name: 'Saved episode title', position_ticks: 9_000_000_000, runtime_ticks: 27_000_000_000, play_method: 'DirectPlay', is_paused: false, last_seen: iso(-2), started_at: iso(-600) };
const transfer = { session_id: 's1', user_id: 'user-a', username: 'alice', device: 'Apple TV', item_id: 'episode-6', source_ref: SOURCE, media_mode: 'range', bytes_in: 5e7, bytes_out: 5e7, started_at: iso(-300), last_seen: iso(-1), media_buffer: { boot_id: 'boot-qa', stream_id: '42' } };

const stream = {
  boot_id: 'boot-qa', stream_id: '42', transfer_id: 'xfer-1', user_id: 'user-a', username: 'alice', device: 'Apple TV', item_id: 'episode-6', source_ref: SOURCE,
  media_mode: 'range', state: 'active', producer_state: 'reading_optional', consumer_state: 'waiting_for_data', allocation_blocker: 'none',
  target_bytes: 4 << 20, owned_bytes: 1 << 20, debt_bytes: 0, private_base_bytes: 32768, queued_bytes: 0, writing_bytes: 0, bytes_read: 5e7, bytes_written: 5e7,
  wait_condition: 'upstream_stall', wait_started_at: iso(-12), wait_duration_ms: 12000, health: 'warning', health_reasons: ['upstream_stall'], started_at: iso(-300), age_ms: 300000,
};

const history = {
  id: 'pb1', user_id: 'user-a', username: 'alice', device: 'Apple TV', item_id: 'episode-6', item_name: 'The Signal', source_ref: SOURCE, play_method: 'DirectPlay',
  audio_conversion: false, started_at: iso(-7200), last_seen_at: iso(-5400), ended_at: iso(-5400), end_reason: 'ended', active: false,
  start_position_ticks: 0, position_ticks: 18_000_000_000, runtime_ticks: 27_000_000_000, bytes_out: 2e9, paused: false, boot_id: 'boot-qa',
};
const completed = {
  id: 'ms1', boot_id: 'boot-qa', stream_id: '40', user_id: 'user-a', username: 'alice', device: 'Apple TV', item_id: 'episode-6', source_ref: SOURCE, media_mode: 'range',
  outcome: 'upstream_error', started_at: iso(-7000), completed_at: iso(-6900), duration_ms: 100000, bytes_read: 1e8, bytes_written: 1e8, peak_owned_bytes: 4 << 20,
  peak_debt_bytes: 0, peak_queued_bytes: 1 << 20, peak_writing_bytes: 0, waits_ms: { upstream_stall: { total: 15000, max: 12000 }, downstream_stall: { total: 40000, max: 900 } }, invariant_observed: false,
};

function metrics(url: URL) {
  const from = Date.parse(url.searchParams.get('from') ?? iso(-86400));
  const to = Date.parse(url.searchParams.get('to') ?? iso(0));
  const step = 300;
  const t: number[] = [];
  for (let s = Math.floor(from / 1000 / step) * step; s < to / 1000; s += step) t.push(s);
  const wave = (base: number) => t.map((_, i) => (i % 7 === 3 ? null : base + Math.sin(i / 4) * base * 0.3));
  const names = ['rps', 'errors_per_min', 'error_rate', 'rejects_per_min', 'mbps_in', 'mbps_out', 'mbps_in_peak', 'mbps_out_peak', 'upstream_latency_avg_ms', 'upstream_latency_max_ms', 'upstream_error_rate', 'playbacks', 'sessions', 'transfers', 'transcodes', 'buffer_budget_bytes', 'buffer_owned_bytes', 'buffer_active', 'buffer_warning', 'buffer_critical', 'buffer_upstream_stalls', 'buffer_downstream_stalls', 'buffer_contention', 'buffer_starvation', 'buffer_health'];
  const series: Record<string, (number | null)[]> = {};
  names.forEach((n, i) => (series[n] = wave(i + 1)));
  return { from: new Date(from).toISOString(), to: new Date(to).toISOString(), step_seconds: step, resolution: '1m', t, series, totals: { covered_minutes: 1000, requests: 50000, errors: 12, rejects: 0, bytes_in: 1e10, bytes_out: 1e10, upstream_requests: 900, upstream_errors: 2, upstream_latency_avg_ms: 140, upstream_latency_max_ms: 2000, playbacks_peak: 3, mbps_out_peak: 80, buffer_warning_peak: 1, buffer_critical_peak: 0 }, boots: [
    { t: t[0], boot_id: 'a', resolution: '1m' },
    { t: t[Math.floor(t.length / 2)], boot_id: 'b', resolution: '1m' },
    { t: Math.floor(t[Math.floor(t.length / 2)] / 3600) * 3600 + 3600, boot_id: 'c', resolution: '1h' },
  ] };
}

interface Options {
  slowDetail?: boolean;
  staleBoot?: boolean;
  // subtitles enables a prepared, queued and invalidated subtitle snapshot.
  subtitles?: boolean;
}

// Unmocked admin API calls of the running test; asserted empty after each test.
let currentUnmatched: string[] = [];

test.beforeEach(() => {
  currentUnmatched = [];
});

test.afterEach(() => {
  expect(currentUnmatched, 'unmocked admin API calls').toEqual([]);
});

async function mockAPI(page: Page, opts: Options & { secondSource?: string } = {}) {
  const calls: string[] = [];
  const unmatched: string[] = [];
  currentUnmatched = unmatched;
  let detailCalls = 0;
  const json = (route: Route, body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });
  await page.route('**/api/collections/_superusers/auth-with-password', (route) => json(route, { token: 'mock-token' }));
  await page.route('**/admin/api/v1/**', async (route) => {
    const url = new URL(route.request().url());
    const p = url.pathname.replace('/admin/api/v1', '');
    calls.push(`${route.request().method()} ${p}${url.search}`);
    if (p === '/session') return json(route, { csrf: 'csrf', superuser_id: 'su', email: 'qa@example.test', expires_at: iso(3600) });
    if (p === '/live') {
      const playbacks = opts.secondSource ? [playback, { ...playback, session_id: 's2', source_ref: opts.secondSource }] : [playback];
      return route.fulfill({ status: 200, contentType: 'text/event-stream', body: `data: ${JSON.stringify({ overview, playbacks, transfers: [transfer] })}\n\n` });
    }
    if (p === '/system') return json(route, { version: 'v0.13.1', boot_id: 'boot-qa', started_at: iso(-3600), uptime_sec: 3600, goroutines: 40, heap_bytes: 1, go_version: 'go1.27.4' });
    if (p === '/history/metrics') return json(route, metrics(url));
    if (p === '/history/summary') return json(route, { playbacks: 4, users: 1, items: 1, span_seconds: 7200, bytes_out: 4e9, top_users: [{ id: 'user-a', label: 'alice', playbacks: 4, span_seconds: 7200 }], top_items: [{ id: 'episode-6', label: 'The Signal', source_ref: SOURCE, playbacks: 4, span_seconds: 7200 }] });
    if (p === '/history/playbacks') return json(route, { items: url.searchParams.get('cursor') ? [] : [history], next_cursor: '', has_more: false });
    if (p === '/history/playbacks/pb1') return json(route, { playback: history, streams: [completed] });
    if (p === '/history/streams') return json(route, { items: [completed], next_cursor: '', has_more: false });
    if (p === '/audit') {
      const cursor = url.searchParams.get('cursor');
      const record = { id: cursor ? 'error-b' : 'error-a', event: 'proxy_media_upstream_failed', error_kind: 'unexpected_eof', direction: 'upstream', status: 206, upstream_status: 206, bytes_transferred: 1048576, duration_ms: 3000, method: 'GET', path: '/Videos/1/stream', created: iso(-60), response_committed: true, is_error: true, severity: 'error' };
      return json(route, { items: [record], next_cursor: cursor ? '' : 'audit-page-2', has_more: !cursor, from: iso(-86400), to: iso(0) });
    }
    if (p.startsWith('/audit/')) return json(route, { id: 'error-a', event: 'proxy_media_upstream_failed', error_kind: 'unexpected_eof', direction: 'upstream', status: 206, upstream_status: 206, bytes_transferred: 1048576, duration_ms: 3000, method: 'GET', path: '/Videos/1/stream', created: iso(-60), response_committed: true, is_error: true, severity: 'error', message: 'upstream closed early' });
    if (p === '/media-buffer/streams') return json(route, { boot_id: 'boot-qa', items: [stream], next_cursor: '', has_more: false, observation_completeness: 'complete' });
    if (p === '/media-buffer/streams/42') {
      if (opts.staleBoot) return json(route, { error: 'stale_boot', message: 'boot changed' }, 409);
      return json(route, { boot_id: 'boot-qa', item: stream });
    }
    if (p === '/media/items') return json(route, { items: url.searchParams.get('ids')!.split(',').map((id) => (id === 'episode-6' ? summaryOf(episode) : { id, source_ref: SOURCE, status: 'missing' })) });
    if (p === '/media/items/episode-6') {
      detailCalls++;
      if (opts.slowDetail && detailCalls === 1) return json(route, { id: 'episode-6', source_ref: SOURCE, status: 'unavailable' });
      return json(route, episode);
    }
    if (p.includes('/images/')) return route.fulfill({ status: 200, contentType: 'image/png', body: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==', 'base64') });
    if (p === '/users') return json(route, {
      items: [{ id: 'user-a', username: 'alice', synthetic_user_id: 'alice', enabled: true, created: iso(-86400 * 30), updated: iso(-86400), active_sessions: 0 }],
      has_more: false, next_cursor: '', total: 1, user_count: 1, active_count: 0,
    });
    if (p === '/users/user-a') return json(route, { id: 'user-a', username: 'alice', synthetic_user_id: 'alice', enabled: true, created: iso(-86400 * 30), updated: iso(-86400) });
    if (p === '/sessions') return json(route, { items: [], has_more: false, next_cursor: '', total: 0, active_count: 0 });
    if (p === '/subtitles') {
      if (!opts.subtitles) return json(route, { enabled: false, boot_id: 'boot-qa', jobs: [], total_jobs: 0, next_cursor: '' });
      return json(route, {
        enabled: true, boot_id: 'boot-qa', workers: 1, active: 1, cache_bytes: 4096, cache_budget: 1 << 20, grants: 2,
        pending_tracks: 3, ready_tracks: 1, total_jobs: 1, next_cursor: '',
        jobs: [
          {
            id: 'job-1', item_id: 'episode-6', source_id: 'source-a', source_name: 'The Signal · S01E06', source_size: 2 ** 31,
            state: 'queued', created_at: iso(-120), updated_at: iso(-5), viewers: 1,
            tracks: [
              { index: 0, language: 'zh', name: 'Chinese', state: 'ready', format: 'vtt', bytes: 2048, cues: 640, reason: '' },
              { index: 1, language: 'en', name: 'English', state: 'unknown', format: '', bytes: 0, cues: 0, reason: '' },
              { index: 2, language: 'und', name: 'Comments', state: 'unavailable', format: 'vtt', bytes: 0, cues: 0, reason: 'cache_capacity_or_storage' },
              { index: 3, language: 'es', name: 'Spanish', state: 'unavailable', bytes: 0, cues: 0, reason: 'route_mismatch' },
            ],
          },
        ],
      });
    }
    if (p === '/transcoding/jobs') return json(route, { boot_id: 'boot-qa', at: iso(0), aggregate: { enabled: false }, items: [], next_cursor: '' });
    unmatched.push(`${route.request().method()} ${p}${url.search}`);
    return json(route, { error: 'not_mocked', message: `unmocked ${p}` }, 501);
  });
  return { calls, unmatched, detailCalls: () => detailCalls };
}

async function open(page: Page, hash: string) {
  await page.goto(`/admin/${hash}`);
  await expect(page.locator('main#main')).toBeVisible();
}

function collectErrors(page: Page): string[] {
  const errors: string[] = [];
  page.on('pageerror', (e) => errors.push(String(e)));
  page.on('console', (m) => {
    if (m.type() === 'error' && !m.text().includes('Failed to load resource')) errors.push(m.text());
  });
  return errors;
}

interface DrawnLabel {
  x: number;
  right: number;
  top: number;
  bottom: number;
}

type ChartCanvas = HTMLCanvasElement & { restartLabels?: Record<string, DrawnLabel> };

// Most tests run against the standard mock; ones with custom routes register them after, so theirs win.
test.beforeEach(async ({ page }) => {
});

// ---- shared fixtures and routes for the regression cases above ----

const json = (route: Route, body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });

const probeOK = { server_id: 'srv', server_name: 'QA Emby', server_version: '4.9', backend_user_id: 'u', latency_ms: 42 };

async function signOutAndIn(page: Page) {
  await page.getByRole('button', { name: 'Account' }).click();
  await page.getByRole('menuitem', { name: 'Sign out' }).click();
  await expect(page.getByRole('heading', { name: 'Sign in' })).toBeVisible();
  await page.fill('#identity', 'qa@example.test');
  await page.fill('#password', 'admin-password');
  await page.getByRole('button', { name: 'Sign In' }).click();
}

const sessionBody = (csrf: string) => ({ csrf, superuser_id: 'su', email: 'qa@example.test', expires_at: iso(3600) });

// Session endpoints for a sign-out/sign-in swap: POST mints the replacement
// session, GET answers 401 while signed out.
async function sessionSwapRoutes(page: Page) {
  let authed = true;
  await page.route(/\/admin\/api\/v1\/session(\/logout)?(\?.*)?$/, (route) => {
    if (route.request().url().includes('/logout')) {
      authed = false;
      return json(route, { ok: true });
    }
    if (route.request().method() === 'POST') {
      authed = true;
      return json(route, sessionBody('csrf-2'));
    }
    return json(route, authed ? sessionBody('csrf-1') : { error: 'unauthorized', message: 'Unauthorized' }, authed ? 200 : 401);
  });
}

// Live SSE frame with a scriptable source for playbacks and transfers.
async function liveSourceRoute(page: Page, frame: () => { playbacks: unknown[]; transfers: unknown[] }) {
  await page.route(/\/admin\/api\/v1\/live(\?.*)?$/, (route) =>
    route.fulfill({ status: 200, contentType: 'text/event-stream', body: `data: ${JSON.stringify({ overview, ...frame() })}\n\n` }),
  );
}

// Opens now-playing and waits for the first catalogue-resolved row.
async function openNowPlaying(page: Page) {
  await open(page, '#/playback?tab=now');
  await expect(page.getByRole('button', { name: 'View media: The Signal' })).toBeVisible();
}

// Batch metadata route: summary items per requested source, counting calls,
// with scriptable failures and per-source names.
async function mockMediaBatches(page: Page) {
  const calls: string[] = [];
  let failing = false;
  let failNext = false;
  let nameBy: (src: string) => string = () => 'The Signal';
  await page.route(/\/admin\/api\/v1\/media\/items\?(.*)?$/, (route) => {
    const src = new URL(route.request().url()).searchParams.get('source_ref') ?? '';
    calls.push(src);
    if (failing || failNext) {
      failNext = false;
      return json(route, { error: 'upstream_timeout', message: 'Emby did not answer' }, 500);
    }
    return json(route, { items: [{ ...summaryOf(episode), source_ref: src, name: nameBy(src) }] });
  });
  return {
    calls,
    fail: (v: boolean) => (failing = v),
    failOnce: () => (failNext = true),
    nameBy: (f: (src: string) => string) => (nameBy = f),
  };
}

// Opens the system page with the flow's base configuration in the form.
async function openUpstreamForm(page: Page, flow: UpstreamMock) {
  void flow;
  await open(page, '#/system');
  await expect(page.locator('#emby_base_url')).toHaveValue('https://emby-a.example.test');
}

// Probe the current form values and open the apply confirmation modal.
async function probeAndOpenModal(page: Page) {
  await page.getByRole('button', { name: 'Test connection' }).click();
  await expect(page.getByText('Connection works', { exact: false })).toBeVisible();
  await page.getByRole('button', { name: 'Apply…' }).click();
}

async function confirmReauth(dialog: Locator) {
  await dialog.locator('#reauth-password').fill('admin-password');
  await dialog.getByRole('button', { name: 'Confirm' }).click();
}

const upstreamFixture = (base_url: string, token_updated_at = iso(-60)) => ({ configured: true, server_id: 'srv', server_name: 'QA Emby', server_version: '4.9', backend_username: 'svc', password_set: true, token_set: true, auth_generation_set: true, base_url, token_updated_at });

interface UpstreamMock {
  applies: { url: string; password: string; force: boolean }[];
  setConfig: (url: string) => void;
  holdApply: (status?: number) => void;
  releaseApply: () => void;
  reconfigures: () => number;
}

async function mockUpstreamFlow(page: Page, baseUrl = 'https://emby-a.example.test'): Promise<UpstreamMock> {
  let currentUrl = baseUrl;
  let release: () => void = () => {};
  let gate: Promise<void> | null = null;
  let releaseStatus = 200;
  let entered = 0;
  const applies: UpstreamMock['applies'] = [];
  await page.route('**/api/collections/_superusers/auth-with-password', (route) => json(route, { token: 'fresh-token' }));
  await page.route(/\/admin\/api\/v1\/(upstream|upstream\/probe|upstream\/reconfigure|session\/reauth)(\?.*)?$/, async (route) => {
    const p = new URL(route.request().url()).pathname.replace('/admin/api/v1', '');
    if (p === '/upstream') return json(route, upstreamFixture(currentUrl));
    if (p === '/upstream/probe') return json(route, probeOK);
    if (p === '/session/reauth') return json(route, { reauth_ticket: 'ticket-1', expires_at: iso(300), csrf: 'csrf', superuser_id: 'su', email: 'qa@example.test' });
    entered++;
    if (gate) await gate;
    const body = route.request().postDataJSON() as { emby_base_url: string; backend_password: string; force: boolean };
    applies.push({ url: body.emby_base_url, password: body.backend_password, force: body.force });
    if (releaseStatus !== 200) return json(route, { error: 'unauthorized', message: 'Unauthorized' }, releaseStatus);
    return json(route, { cleanup_warning: '', upstream: upstreamFixture(body.emby_base_url, iso(0)) });
  });
  return {
    applies,
    setConfig: (url) => (currentUrl = url),
    holdApply: (status = 200) => {
      releaseStatus = status;
      gate = new Promise<void>((r) => (release = r));
    },
    releaseApply: () => release(),
    reconfigures: () => entered,
  };
}

test('now playing shows catalogue metadata fetched in one batch', async ({ page }) => {
  await mockAPI(page);
  const errors = collectErrors(page);
  const api = await mockAPI(page);
  await open(page, '#/playback?tab=now');
  await expect(page.getByRole('button', { name: 'View media: The Signal' })).toBeVisible();
  await expect(page.getByText('Beyond the Horizon · S01E06 · 2025')).toBeVisible();
  await expect(page.getByText('alice').first()).toBeVisible();
  await expect(page.getByText('Direct play')).toBeVisible();
  expect(api.calls.filter((c) => c.startsWith('GET /media/items?')).length).toBe(1);
  expect(errors).toEqual([]);
});

test('user details identify legacy synthetic IDs', async ({ page }) => {
  await mockAPI(page);
  await open(page, '#/users/user-a');
  await expect(page.getByText(/Legacy synthetic user ID/)).toBeVisible();
});

test('user search reaches unloaded accounts and starts from the first page', async ({ page }) => {
  await mockAPI(page);
  const accounts = Array.from({ length: 501 }, (_, index) => ({
    id: `user-${index}`, username: `viewer-${String(index).padStart(3, '0')}`, synthetic_user_id: `legacy-${index}`,
    enabled: true, created: iso(-3600), updated: iso(-3600), active_sessions: index === 500 ? 7 : 1,
  }));
  await page.route(/\/admin\/api\/v1\/users(\?.*)?$/, (route) => {
    const params = new URL(route.request().url()).searchParams;
    const q = params.get('q')?.toLowerCase() ?? '';
    const results = accounts.filter((u) => u.username.includes(q) || u.synthetic_user_id.includes(q));
    const start = Number(params.get('cursor'));
    const end = start + Number(params.get('limit') || 500);
    return json(route, {
      items: results.slice(start, end), has_more: end < results.length, next_cursor: end < results.length ? String(end) : '',
      total: results.length, user_count: accounts.length, active_count: 507,
    });
  });
  await open(page, '#/users');
  const list = page.getByRole('list', { name: 'Users', exact: true });
  const more = page.getByRole('button', { name: 'Load more' });
  await expect(list.getByRole('listitem')).toHaveCount(100);
  await more.click();
  await expect(list.getByRole('listitem')).toHaveCount(200);
  const search = page.getByRole('searchbox', { name: 'Search users' });
  await search.fill('LEGACY-500');
  await expect(list.getByRole('listitem')).toHaveCount(1);
  await expect(list).toContainText('viewer-500');
  await expect(list).toContainText('7 devices');
  await expect(more).toHaveCount(0);
  await expect(page.getByRole('tab', { name: /Users/ })).toContainText('501');
  await expect(page.getByRole('tab', { name: /Signed-in devices/ })).toContainText('507');
});

test('session pages keep the selected scope and update device counts after sign-out', async ({ page }) => {
  await page.clock.install();
  await mockAPI(page);
  const devices = [
    { id: 'ended', device: 'Old phone', active: false },
    { id: 'first', device: 'Living room', active: true },
    { id: 'last', device: 'Kitchen', active: true },
  ];
  const activeCount = () => devices.filter((s) => s.active).length;
  const owner = (id: string) => id === 'new' ? 'bob' : 'alice';
  await page.route(/\/admin\/api\/v1\/users(\?.*)?$/, (route) => json(route, {
    items: ['alice', 'bob'].map((username) => ({
      id: `user-${username[0]}`, username, synthetic_user_id: username, enabled: true,
      created: iso(-3600), updated: iso(-3600),
      active_sessions: devices.filter((d) => d.active && owner(d.id) === username).length,
    })),
    total: 2, user_count: 2, active_count: activeCount(), has_more: false, next_cursor: '',
  }));
  await page.route(/\/admin\/api\/v1\/sessions(\?.*)?$/, (route) => {
    const params = new URL(route.request().url()).searchParams;
    const rows = params.get('active') === 'true' ? devices.filter((d) => d.active) : devices;
    const start = Number(params.get('cursor'));
    const more = start + 1 < rows.length;
    const items = rows.slice(start, start + 1).map((d) => ({
      ...d, gateway_user_id: `user-${owner(d.id)[0]}`, gateway_username: owner(d.id), created: iso(-3600), expires_at: iso(d.active ? 3600 : -1),
    }));
    return json(route, { items, has_more: more, next_cursor: more ? String(start + 1) : '', total: rows.length, active_count: activeCount() });
  });
  await page.route('**/sessions/last/revoke', (route) => {
    expect(route.request().method()).toBe('POST');
    devices[2].active = false;
    return json(route, { revoked: true });
  });
  await open(page, '#/users?tab=sessions');
  const panel = page.getByRole('tabpanel', { name: /Signed-in devices/ });
  await expect(panel).toContainText('2 active');
  await expect(panel).toContainText('Living room');
  await panel.getByRole('button', { name: 'Load more' }).click();
  await panel.getByRole('listitem').filter({ hasText: 'Kitchen' }).getByRole('button', { name: 'Sign out' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Sign out', exact: true }).click();
  await expect(panel).toContainText('1 active');
  await expect(panel).not.toContainText('Kitchen');
  await expect(page.getByRole('tab', { name: /Signed-in devices/ })).toContainText('1');
  await panel.getByRole('button', { name: 'All', exact: true }).click();
  await expect(panel).toContainText('Old phone');
  await page.getByRole('tab', { name: /Users/ }).click();
  await expect(page.getByRole('tabpanel')).toContainText(/\b1 device/);
  await page.getByRole('tab', { name: /Signed-in devices/ }).click();
  await expect(panel).toContainText('Living room');
  // A login offsets an expiry, so the global total cannot signal the change.
  devices[1].active = false;
  devices.push({ id: 'new', device: 'Office', active: true });
  await page.clock.fastForward(31_000);
  await expect(panel).toContainText('Office');
  await page.getByRole('tab', { name: /Users/ }).click();
  const userRows = page.getByRole('tabpanel').getByRole('listitem');
  await expect(userRows.filter({ hasText: 'alice' })).toContainText('0 devices');
  await expect(userRows.filter({ hasText: 'bob' })).toContainText(/\b1 device/);
  await page.getByRole('tab', { name: /Signed-in devices/ }).click();
  await expect(panel).toContainText('Office');
  devices[3].active = false;
  await page.clock.fastForward(31_000);
  await expect(panel).toContainText('No sessions');
  await expect(page.getByRole('tab', { name: /Signed-in devices/ })).toContainText('0');
  await page.getByRole('tab', { name: /Users/ }).click();
  await expect(userRows.filter({ hasText: 'bob' })).toContainText('0 devices');
});

test('device pages keep the user filter when loading older sessions', async ({ page }) => {
  await mockAPI(page);
  let failNextPage = true;
  await page.route(/\/admin\/api\/v1\/sessions(\?.*)?$/, (route) => {
    const params = new URL(route.request().url()).searchParams;
    const older = params.get('cursor') === 'older';
    if (older && failNextPage) {
      failNextPage = false;
      return json(route, { error: 'invalid_query', message: 'Unable to read the second page' }, 400);
    }
    const user = params.get('user_id');
    const device = user !== 'user-a' ? 'Unrelated account' : older ? 'Tablet' : 'Phone';
    const item = { id: device, device, gateway_user_id: user, active: true, created: iso(-3600), expires_at: iso(3600) };
    return json(route, { items: [item], has_more: !older, next_cursor: older ? '' : 'older', total: 2, active_count: 2 });
  });
  await open(page, '#/users/user-a?tab=devices');
  const devices = page.getByRole('tabpanel', { name: 'Devices' });
  await expect(devices).toContainText('Phone');
  await devices.getByRole('button', { name: 'Load more' }).click();
  await expect(devices.getByRole('alert')).toBeVisible();
  await expect(devices).toContainText('Phone');
  await devices.getByRole('button', { name: 'Retry' }).click();
  await expect(devices).toContainText('Tablet');
  await expect(devices).not.toContainText('Unrelated account');
  await expect(devices.getByRole('button', { name: 'Load more' })).toHaveCount(0);
});

test('watch history refreshes loaded pages and shows each session once', async ({ page }) => {
  await page.clock.install();
  await mockAPI(page);
  const errors = collectErrors(page);
  let refreshed = false;
  await page.route('**/history/playbacks?**', (route) => {
    const params = new URL(route.request().url()).searchParams;
    expect(params.get('user_id')).toBe('user-a');
    const older = { ...history, id: 'pb2', device: 'Tablet' };
    if (params.get('cursor')) {
      return json(route, { items: [history, older], has_more: false, next_cursor: '' });
    }
    return json(route, { items: [{ ...history, device: refreshed ? 'New device' : history.device }], has_more: true, next_cursor: 'past' });
  });
  await open(page, '#/users/user-a');
  const panel = page.getByRole('tabpanel', { name: 'Watch history' });
  await panel.getByRole('button', { name: 'Load more' }).click();
  const rows = panel.locator('tbody tr');
  await expect(rows).toHaveCount(2);
  refreshed = true;
  await page.clock.fastForward(61_000);
  await expect(rows.first()).toContainText('New device');
  await expect(rows.last()).toContainText('Tablet');
  await expect(rows).toHaveCount(2);
  expect(errors).toEqual([]);
});

test('user library distinguishes unverified media and retries without linking to another source', async ({ page }) => {
  await mockAPI(page);
  let verified = false;
  await page.route('**/users/user-a/media?**', (route) => json(route, {
    items: [
      { id: 'saved', item_id: 'episode-6', item_name: 'Saved title', metadata_status: verified ? 'available' : 'unavailable', source_ref: verified ? SOURCE : '' },
      { id: 'other', item_id: 'other', item_name: 'Other source', metadata_status: 'source_changed' },
      { id: 'missing', item_id: 'missing', item_name: 'Missing title', metadata_status: 'missing' },
      { id: 'reused', item_id: 'reused', item_name: 'Old title', metadata_status: 'identity_mismatch' },
    ],
    has_more: false,
  }));
  await open(page, '#/users/user-a?tab=library');
  const library = page.getByRole('tabpanel', { name: 'Library state' });
  const rows = library.getByRole('listitem');
  const saved = rows.filter({ hasText: 'Saved title' });
  await expect(saved).toContainText('Media details are temporarily unavailable');
  await expect(saved.getByRole('button')).toHaveCount(0);
  await expect(rows.filter({ hasText: 'Other source' })).toContainText('Different library source');
  await expect(rows.filter({ hasText: 'Missing title' })).toContainText('No longer in the library');
  await expect(rows.filter({ hasText: 'Old title' })).toContainText('The library item changed since it was saved');
  verified = true;
  const retry = library.getByRole('button', { name: 'Retry', exact: true });
  await retry.click();
  await expect(rows.getByRole('button', { name: 'View media: The Signal' })).toBeVisible();
  await expect(retry).toHaveCount(0);
});

test('media sheet keeps the route, closes with Escape and survives reload', async ({ page }) => {
  await mockAPI(page);
  await open(page, '#/playback?tab=now');
  await page.getByRole('button', { name: 'View media: The Signal' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByRole('heading', { name: 'The Signal' })).toBeVisible();
  await expect(dialog.getByText('1920×1080')).toBeVisible();
  await expect(page).toHaveURL(/tab=now.*media=episode-6/);
  await page.reload();
  await expect(page.getByRole('dialog').getByText('A distress call pulls the crew off course.')).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(page.getByRole('dialog')).toHaveCount(0);
  await expect(page).not.toHaveURL(/media=/);
  await expect(page).toHaveURL(/tab=now/);
});

test('a slow catalogue is retried automatically until metadata arrives', async ({ page }) => {
  await mockAPI(page);
  const api = await mockAPI(page, { slowDetail: true });
  await open(page, `#/playback?tab=now&media=episode-6&media_source=${SOURCE}`);
  await expect(page.getByRole('dialog').getByText('A distress call pulls the crew off course.')).toBeVisible({ timeout: 15_000 });
  expect(api.detailCalls()).toBeGreaterThanOrEqual(2);
});

test('buffer deep link explains who is waiting', async ({ page }) => {
  const api = await mockAPI(page);
  await open(page, '#/performance?tab=buffer&stream=boot-qa:42');
  const region = page.getByRole('region', { name: 'Stream 42 detail' });
  await expect(region).toBeVisible();
  await expect(region.getByText('Emby has stopped sending data', { exact: false }).first()).toBeVisible();
  await expect(region.getByText('Waiting here')).toBeVisible();
  expect(api.calls.some((c) => c.startsWith('GET /media-buffer/streams/42?boot_id=boot-qa'))).toBe(true);
  await expect(page.getByText('Emby is slow to send data for 1 streams.')).toBeVisible();
});

test('a stream link from before a restart says so', async ({ page }) => {
  await mockAPI(page);
  await mockAPI(page, { staleBoot: true });
  await open(page, '#/performance?tab=buffer&stream=old-boot:42');
  await expect(page.getByText(/gateway restarted after this link was created/i)).toBeVisible();
});

test('a limited stream snapshot adds the observation hint until a complete one replaces it', async ({ page }) => {
  await page.clock.install();
  await mockAPI(page);
  // The live overview stays complete; the same-boot stream snapshot alone reports limited.
  let observation: 'limited' | 'complete' = 'limited';
  await page.route(/\/admin\/api\/v1\/media-buffer\/streams(\?.*)?$/, (route) =>
    json(route, { boot_id: 'boot-qa', items: [stream], next_cursor: '', has_more: false, observation_completeness: observation }),
  );

  await open(page, '#/performance?tab=buffer');
  const hint = page.getByText(/not individually observed|没有被单独观测/);
  await expect(hint).toHaveCount(1);

  // The stream list polls every 3 s: advance the clock instead of waiting, retrying past async settle.
  observation = 'complete';
  await expect
    .poll(async () => {
      await page.clock.fastForward(3_100);
      return hint.count();
    }, { timeout: 10_000 })
    .toBe(0);
});

test('history charts render with legends, gaps and restart markers', async ({ page }) => {
  await mockAPI(page);
  await page.addInitScript(() => {
    const fillText = CanvasRenderingContext2D.prototype.fillText;
    CanvasRenderingContext2D.prototype.fillText = function (text, x, y, maxWidth) {
      if (typeof text === 'string' && text.startsWith('restart')) {
        const labels = ((this.canvas as ChartCanvas).restartLabels ??= {});
        const bounds = this.measureText(text);
        labels[text] = { x, right: x + bounds.width, top: y - bounds.actualBoundingBoxAscent, bottom: y + bounds.actualBoundingBoxDescent };
      }
      fillText.call(this, text, x, y, maxWidth);
    };
  });
  const errors = collectErrors(page);
  await open(page, '#/traffic?range=24h');
  const chart = page.getByRole('region', { name: 'Outbound bandwidth' });
  await expect(chart.locator('canvas').first()).toBeVisible();
  await expect(chart.getByText('Peak second')).toBeVisible();

  // These two markers are close enough to need separate label rows.
  const drawn = () => chart.locator('canvas').first().evaluate((canvas: ChartCanvas) => canvas.restartLabels ?? {});
  await expect.poll(async () => Object.keys(await drawn())).toEqual(['restart', 'restart (hour only)']);
  const { restart: minute, 'restart (hour only)': hour } = await drawn();
  expect(hour.x).toBeLessThan(minute.right);
  expect(hour.top).toBeGreaterThan(minute.bottom);

  await page.getByRole('button', { name: 'Time range' }).click();
  await page.getByRole('option', { name: 'Last 7 days' }).click();
  await expect(page).toHaveURL(/range=7d/);
  expect(errors).toEqual([]);
});

test('playback history opens a detail with its delivery streams', async ({ page }) => {
  await mockAPI(page);
  await open(page, '#/playback?tab=history');
  await page.getByRole('button', { name: 'Details for The Signal' }).first().click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByText('Emby error')).toBeVisible();
  await expect(dialog.getByText(/Emby stalled 12 s/)).toBeVisible();
  // Long totals made of short ordinary waits are not stalls.
  await expect(dialog.getByText(/Client stopped reading/)).toHaveCount(0);
  await expect(page).toHaveURL(/playback=pb1/);
});

test('log filters apply to the request and paging keeps them', async ({ page }) => {
  const api = await mockAPI(page);
  await open(page, '#/traffic?tab=logs&view=errors');
  await expect(page.getByText('Interrupted').first()).toBeVisible();
  await page.getByRole('button', { name: /Filters/ }).click();
  await page.selectOption('#f-direction', 'upstream');
  await page.fill('#f-kind', 'unexpected_eof');
  await page.getByRole('button', { name: 'Apply filters' }).click();
  await expect.poll(() => api.calls.filter((c) => c.startsWith('GET /audit?')).at(-1)).toContain('error_kind=unexpected_eof');
  await page.getByRole('button', { name: 'Load more' }).click();
  await expect(page.getByText('2 records loaded')).toBeVisible();
  const cursorCall = api.calls.find((c) => c.includes('cursor=audit-page-2'));
  expect(cursorCall).toContain('direction=upstream');
  await page.getByRole('button', { name: /Connection ended early error-a/ }).click();
  const details = page.getByRole('region', { name: 'Audit record details' });
  await expect(details.getByText(/already started/)).toBeVisible();
  await expect(details.getByText('206 / 206')).toBeVisible();
  await expect(details.getByText('1.0 MB')).toBeVisible();
});

test('phone layout keeps sheets and charts inside the screen', async ({ page }) => {
  await mockAPI(page);
  await page.setViewportSize({ width: 390, height: 844 });
  for (const hash of ['#/', '#/performance?tab=buffer', '#/traffic', '#/playback?tab=history']) {
    await open(page, hash);
    await page.waitForTimeout(300);
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    expect(overflow, hash).toBeLessThanOrEqual(1);
  }
  await open(page, `#/playback?tab=now&media=episode-6&media_source=${SOURCE}`);
  const box = await page.getByRole('dialog').boundingBox();
  expect(box!.x).toBeGreaterThanOrEqual(0);
  expect(box!.width).toBeLessThanOrEqual(390);
});

test('subtitle preparation reports pending, ready and invalidated state', async ({ page }) => {
  const errors = collectErrors(page);
  const api = await mockAPI(page, { subtitles: true });
  await open(page, '#/performance?tab=subtitles');
  // One status line covers the whole snapshot, and the source row counts only
  // what is actually prepared.
  await expect(page.getByText('Subtitle tracks · 3 unprepared · 1 cached')).toBeVisible();
  await expect(page.getByText('1/4 ready')).toBeVisible();
  await expect(page.getByText('Queued').first()).toBeVisible();
  // The details panel presents the same preparation state per track.
  await page.getByRole('button', { name: 'Subtitle details for The Signal · S01E06' }).click();
  const sheet = page.getByRole('dialog');
  await expect(sheet.getByText('Chinese')).toBeVisible();
  await expect(sheet.getByText('Prepared and cached for delivery.')).toBeVisible();
  await expect(sheet.getByText('Hidden until preparation succeeds.')).toBeVisible();
  await expect(sheet.getByText('The subtitle cache is full or storage is unavailable.')).toBeVisible();
  await expect(sheet.getByText(/subtitle and PlaybackInfo must use the same Emby endpoint/)).toBeVisible();
  expect(api.calls.some((c) => c.startsWith('GET /subtitles'))).toBeTruthy();
  expect(errors).toEqual([]);
});

test('a refused upstream change retries with the same reauth ticket', async ({ page }) => {
  await mockAPI(page);
  let passwordLogins = 0;
  let reauths = 0;
  const applies: { force: boolean; ticket: string | undefined }[] = [];
  const upstream = { configured: true, server_id: 'srv', server_name: 'QA Emby', server_version: '4.9', backend_username: 'svc', password_set: true, token_set: true, auth_generation_set: true, base_url: 'https://emby.example.test', token_updated_at: iso(-60) };
  const json = (route: Route, body: unknown, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });
  // Registered after mockAPI, so these win for the routes they cover.
  await page.route('**/api/collections/_superusers/auth-with-password', (route) => {
    passwordLogins++;
    return json(route, { token: 'fresh-token' });
  });
  await page.route(/\/admin\/api\/v1\/(upstream|upstream\/probe|upstream\/reconfigure|session\/reauth)(\?.*)?$/, (route) => {
    const p = new URL(route.request().url()).pathname.replace('/admin/api/v1', '');
    if (p === '/upstream') return json(route, upstream);
    if (p === '/upstream/probe') return json(route, { server_id: 'srv', server_name: 'QA Emby', server_version: '4.9', backend_user_id: 'u', latency_ms: 42 });
    if (p === '/session/reauth') {
      reauths++;
      return json(route, { reauth_ticket: `ticket-${reauths}`, expires_at: iso(300), csrf: 'csrf', superuser_id: 'su', email: 'qa@example.test' });
    }
    const body = route.request().postDataJSON() as { force: boolean };
    applies.push({ force: body.force, ticket: route.request().headers()['x-admin-reauth'] });
    // Like the server: an active-media refusal leaves the ticket unspent.
    if (!body.force) return json(route, { error: 'active_media_load', message: 'Active media load' }, 409);
    return json(route, { cleanup_warning: '', upstream });
  });

  await open(page, '#/system');
  await expect(page.locator('#emby_base_url')).toHaveValue('https://emby.example.test');
  await page.getByRole('button', { name: 'Test connection' }).click();
  await page.getByRole('button', { name: 'Apply…' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.locator('#reauth-password').fill('admin-password');
  await dialog.getByRole('button', { name: 'Confirm' }).click();
  await expect(dialog.getByText(/Media is playing right now/)).toBeVisible();
  // The ticket is still valid, so the retry does not ask for the password.
  await expect(dialog.locator('#reauth-password')).toHaveCount(0);
  await dialog.getByLabel(/Apply even if media is playing/).check();
  await dialog.getByRole('button', { name: 'Confirm' }).click();
  await expect(page.getByText('Emby connection updated')).toBeVisible();
  expect(applies).toEqual([
    { force: false, ticket: 'ticket-1' },
    { force: true, ticket: 'ticket-1' },
  ]);
  expect(passwordLogins).toBe(1);
  expect(reauths).toBe(1);
});


test('upstream edits survive background token rotation and reset explicitly', async ({ page }) => {
  await mockAPI(page);
  await page.clock.install();
  let reads = 0;
  const upstreamBase = { configured: true, server_id: 'srv', server_name: 'QA Emby', server_version: '4.9', backend_username: 'svc', password_set: true, token_set: true, auth_generation_set: true, base_url: 'https://emby.example.test', token_updated_at: iso(-60) };
  await page.route(/\/admin\/api\/v1\/upstream(\?.*)?$/, (route) => {
    reads++;
    return json(route, { ...upstreamBase, token_updated_at: iso(-60 + reads * 10) });
  });

  await open(page, '#/system');
  await expect(page.locator('#emby_base_url')).toHaveValue('https://emby.example.test');
  await page.fill('#emby_base_url', 'https://edited.example.test');
  await page.fill('#backend_password', 'new-secret');
  // Advance past TanStack Query's 15 s staleTime and trigger visibilitychange refetch.
  await page.clock.fastForward(20_000);
  await page.evaluate(() => window.dispatchEvent(new Event('visibilitychange')));
  await expect.poll(() => reads).toBeGreaterThanOrEqual(2);
  await expect(page.locator('#emby_base_url')).toHaveValue('https://edited.example.test');
  await expect(page.locator('#backend_password')).toHaveValue('new-secret');

  await page.getByRole('button', { name: 'Reset edits' }).click();
  await expect(page.locator('#emby_base_url')).toHaveValue('https://emby.example.test');
  await expect(page.locator('#backend_password')).toHaveValue('');
});

test('browser back and forward close and reopen the media sheet', async ({ page }) => {
  await mockAPI(page);
  await open(page, '#/playback?tab=now');
  await page.getByRole('button', { name: 'View media: The Signal' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByRole('heading', { name: 'The Signal' })).toBeVisible();
  await expect(page).toHaveURL(/media=episode-6/);

  await page.goBack();
  await expect(page.getByRole('dialog')).toHaveCount(0);
  await expect(page).not.toHaveURL(/media=/);
  await expect(page).toHaveURL(/tab=now/);

  await page.goForward();
  await expect(dialog.getByRole('heading', { name: 'The Signal' })).toBeVisible();
  await expect(page).toHaveURL(/media=episode-6/);

  // Closing replaces the open entry, so Back from the closed sheet does not reopen it.
  await page.keyboard.press('Escape');
  await expect(page.getByRole('dialog')).toHaveCount(0);
  await page.goBack();
  await expect(page.getByRole('dialog')).toHaveCount(0);
  await expect(page).not.toHaveURL(/media=/);
});

test('ordinary links navigate to user details and browser back returns', async ({ page }) => {
  await mockAPI(page);
  await open(page, '#/users');
  await page.getByRole('link', { name: /alice/ }).first().click();
  await expect(page).toHaveURL(/#\/users\/user-a/);
  await expect(page.getByRole('heading', { name: 'alice', level: 1 })).toBeVisible();
  await page.goBack();
  await expect(page.getByRole('heading', { name: 'Users', exact: true, level: 1 })).toBeVisible();
  await expect(page).toHaveURL(/#\/users(\?|$)/);
});

test('malformed hash escape lands on not-found without throwing', async ({ page }) => {
  await mockAPI(page);
  const errors = collectErrors(page);
  await mockAPI(page);
  await open(page, '#/users/%E0%A4%A');
  await expect(page.getByRole('heading', { name: 'Page not found', level: 1 })).toBeVisible();
  expect(errors).toEqual([]);
});

test('page chunk failure shows recovery UI and recovers on retry', async ({ page }) => {
  await mockAPI(page);
  await open(page, '#/');
  await expect(page.getByRole('heading', { name: 'Overview', exact: true, level: 1 })).toBeVisible();
  let failOnce = true;
  await page.route(/\/admin\/assets\/Users-[^/]+\.js$/, (route) => {
    if (failOnce) {
      failOnce = false;
      return route.fulfill({ status: 404, contentType: 'text/plain', body: 'not found' });
    }
    return route.continue();
  });
  await page.getByRole('navigation', { name: 'Main' }).first().getByRole('link', { name: 'Users', exact: true }).click();
  await expect(page.getByRole('alert')).toContainText(/connection dropped|gateway was updated/i);
  await expect(page.getByRole('button', { name: 'Reload' })).toBeVisible();
  await page.getByRole('button', { name: 'Retry' }).click();
  await expect(page.getByRole('heading', { name: 'Users', exact: true, level: 1 })).toBeVisible();
});

test('Chinese bundle failure falls back to English without persisting zh', async ({ page }) => {
  await mockAPI(page);
  let blockZh = true;
  await page.route(/\/admin\/assets\/zh-[^/]+\.js$/, (route) => {
    if (blockZh) return route.fulfill({ status: 404, contentType: 'text/plain', body: 'missing' });
    return route.continue();
  });
  await open(page, '#/');
  await page.getByRole('button', { name: 'Switch language' }).click();
  await expect(page.getByText('Could not load language pack')).toBeVisible();
  await expect(page.getByRole('heading', { name: 'Overview', exact: true, level: 1 })).toBeVisible();
  expect(await page.evaluate(() => localStorage.getItem('gateway-admin.locale'))).not.toBe('zh');

  blockZh = false;
  await page.getByRole('button', { name: 'Switch language' }).click();
  await expect(page.getByRole('heading', { name: '概览', exact: true, level: 1 })).toBeVisible();
  expect(await page.evaluate(() => localStorage.getItem('gateway-admin.locale'))).toBe('zh');
});

test('media metadata is source-scoped in TanStack Query and cleared on sign out', async ({ page }) => {
  const api = await mockAPI(page);
  let liveSource = SOURCE;
  await sessionSwapRoutes(page);
  await liveSourceRoute(page, () => ({ playbacks: [{ ...playback, source_ref: liveSource }], transfers: [{ ...transfer, source_ref: liveSource }] }));
  const batch = await mockMediaBatches(page);
  const named = (src: string) => (src === 'catalogue-other' ? 'Other Source Title' : 'The Signal');
  batch.nameBy(named);

  await openNowPlaying(page);
  expect(batch.calls).toEqual([SOURCE]);

  // Sign out clears cached media, so a new session re-fetches from the new source.
  liveSource = 'catalogue-other';
  await signOutAndIn(page);
  await expect(page.getByRole('button', { name: 'View media: Other Source Title' })).toBeVisible();
  expect(batch.calls).toEqual([SOURCE, 'catalogue-other']);

  // The same source and item in a third session still re-fetches: the earlier cache belonged to the retired session.
  liveSource = SOURCE;
  await signOutAndIn(page);
  await expect(page.getByRole('button', { name: 'View media: The Signal' })).toBeVisible();
  expect(batch.calls).toEqual([SOURCE, 'catalogue-other', SOURCE]);
  expect(api.unmatched).toEqual([]);
});

test('media metadata is source-scoped within one session for the same item id', async ({ page }) => {
  const OTHER = 'catalogue-other';
  await mockAPI(page, { secondSource: OTHER });
  const batch = await mockMediaBatches(page);
  batch.nameBy((src) => (src === OTHER ? 'Other Source Title' : 'The Signal'));

  await open(page, '#/playback?tab=now');
  // One item id on two sources resolves into two independent entries.
  await expect(page.getByRole('button', { name: 'View media: The Signal' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'View media: Other Source Title' })).toBeVisible();
  expect(batch.calls.slice().sort()).toEqual([OTHER, SOURCE].sort());
});

test('a replacement session retires the media cache without a sign-out', async ({ page }) => {
  await mockAPI(page);
  let csrfToken = 'csrf-1';
  await page.route(/\/admin\/api\/v1\/session(\?.*)?$/, (route) => json(route, sessionBody(csrfToken)));
  const batch = await mockMediaBatches(page);

  await openNowPlaying(page);
  expect(batch.calls.length).toBe(1);

  // Another tab signs in: the next session check adopts the replacement cookie, retires the old cache and re-resolves rows.
  csrfToken = 'csrf-2';
  await expect.poll(() => batch.calls.length, { timeout: 20_000 }).toBeGreaterThanOrEqual(2);
  await expect(page.getByRole('button', { name: 'View media: The Signal' })).toBeVisible();
});

test('a held batch from the retired session never reaches the new session cache', async ({ page }) => {
  await mockAPI(page);
  await sessionSwapRoutes(page);
  let batches = 0;
  let release: () => void = () => {};
  const gate = new Promise<void>((r) => (release = r));
  await page.route(/\/admin\/api\/v1\/media\/items\?(.*)?$/, async (route) => {
    batches++;
    // The old session's first batch resolves late: it may neither write the new session's cache nor end its session.
    if (batches === 1) {
      await gate;
      return json(route, { error: 'unauthorized', message: 'Unauthorized' }, 401);
    }
    return json(route, { items: [summaryOf(episode)] });
  });

  await open(page, '#/playback?tab=now');
  await expect.poll(() => batches).toBe(1);
  // Swap sessions while the old one's batch is still in flight.
  await signOutAndIn(page);
  release();
  await expect(page.getByRole('button', { name: 'View media: The Signal' })).toBeVisible({ timeout: 20_000 });
  expect(batches).toBe(2);
  // The retired session's answer belongs to it: the new login survives and the rows stay resolved.
  await expect(page.getByRole('heading', { name: 'Sign in' })).toHaveCount(0);
  await page.waitForTimeout(1500);
  await expect(page.getByRole('button', { name: 'View media: The Signal' })).toBeVisible();
});

test('Buffer keeps the stream title during a failed detail lookup and recovers across reload', async ({ page }) => {
  await mockAPI(page);
  let details = 0;
  await page.route(/\/admin\/api\/v1\/media\/items\/episode-6(\?.*)?$/, (route) => {
    details++;
    return json(route, details === 1 ? { id: 'episode-6', source_ref: SOURCE, status: 'unavailable' } : episode);
  });

  await open(page, '#/performance?tab=buffer&stream=boot-qa:42');
  const stream = page.getByRole('region', { name: 'Stream 42 detail' });
  await stream.getByRole('button', { name: 'View media: The Signal' }).click();
  const dialog = page.getByRole('dialog');
  // A transient 200 "unavailable" keeps the batch-warmed title and context instead of reverting to a bare id.
  await expect.poll(() => details).toBe(1);
  await expect(dialog.getByRole('heading', { name: 'The Signal' })).toBeVisible();
  await expect(dialog.getByText('Beyond the Horizon', { exact: false })).toBeVisible();
  // The retry budget is independent of the batch writes; the detail succeeds.
  await expect(dialog.getByText('A distress call pulls the crew off course.')).toBeVisible({ timeout: 15_000 });
  expect(details).toBeGreaterThanOrEqual(2);
  await page.reload();
  await expect(dialog.getByRole('heading', { name: 'The Signal' })).toBeVisible();
  await expect(dialog.getByText('A distress call pulls the crew off course.')).toBeVisible();
  await dialog.getByRole('button', { name: 'Close' }).click();
  await expect(stream).toBeVisible();
});

test('a failed metadata batch keeps the rows and the retry resolves them', async ({ page }) => {
  await mockAPI(page);
  const batch = await mockMediaBatches(page);
  batch.failOnce();

  await open(page, '#/playback?tab=now');
  // Failed first batch: rows keep the playback fallback name in the slow-catalogue state.
  await expect(page.getByText('Waiting for Emby…').first()).toBeVisible();
  await expect(page.getByText('Saved episode title').first()).toBeVisible();
  expect(batch.calls).toEqual([SOURCE]);

  // The sweep re-requests after the retry TTL and the catalogue metadata replaces the fallback.
  await expect(page.getByRole('button', { name: 'View media: The Signal' })).toBeVisible({ timeout: 20_000 });
  await expect(page.getByText('Beyond the Horizon · S01E06 · 2025').first()).toBeVisible();
  expect(batch.calls.length).toBeGreaterThanOrEqual(2);
});

test('kept metadata survives failures, recovery clears stale, and watched rows outlive the GC window', async ({ page }) => {
  await mockAPI(page);
  await page.clock.install();
  const batch = await mockMediaBatches(page);

  await openNowPlaying(page);
  expect(batch.calls.length).toBe(1);

  // A failing refresh past the available TTL keeps the last known metadata instead of reverting to the slow-catalogue state.
  batch.fail(true);
  await page.clock.fastForward(11 * 60_000);
  await expect.poll(() => batch.calls.length, { timeout: 10_000 }).toBeGreaterThanOrEqual(2);
  await expect(page.getByRole('button', { name: 'View media: The Signal' })).toBeVisible();
  await expect(page.getByText('Beyond the Horizon · S01E06 · 2025').first()).toBeVisible();
  await expect(page.getByText('Waiting for Emby…')).toHaveCount(0);

  // Recovery omits `stale`: the long TTL returns, no short-cadence re-fetch.
  batch.fail(false);
  const recovered = batch.calls.length;
  await expect.poll(() => batch.calls.length, { timeout: 15_000 }).toBeGreaterThan(recovered);
  const healthy = batch.calls.length;
  await page.clock.fastForward(4 * 60_000);
  await noMoreBatches(page, batch, healthy);

  // A continuously visible row keeps its metadata past the 15-minute unobserved-GC deadline.
  await page.clock.fastForward(4 * 60_000);
  await noMoreBatches(page, batch, healthy);
});

// Advances the clock past settle intervals while asserting no batch is due.
async function noMoreBatches(page: Page, batch: { calls: string[] }, count: number) {
  await expect
    .poll(
      async () => {
        await page.clock.fastForward(30_000);
        return batch.calls.length;
      },
      { timeout: 10_000, intervals: [500] },
    )
    .toBe(count);
}

// Contract: bodies that cannot satisfy the expected shape surface typed error states instead of null data or a crash.
const responseShapeCases: { name: string; fulfill: { status: number; contentType?: string; headers?: Record<string, string>; body: string }; alert: RegExp }[] = [
  { name: 'a null JSON body', fulfill: { status: 200, contentType: 'application/json', body: 'null' }, alert: /empty response/i },
  { name: 'an empty 200 body', fulfill: { status: 200, contentType: 'application/json', body: '' }, alert: /empty response/i },
  { name: 'an empty 204 body', fulfill: { status: 204, body: '' }, alert: /empty response/i },
  { name: 'a non-JSON 2xx body', fulfill: { status: 200, contentType: 'text/html', body: '<html><body>proxy login</body></html>' }, alert: /non-JSON/i },
  { name: 'a numeric envelope message', fulfill: { status: 500, contentType: 'application/json', body: JSON.stringify({ error: 'boom', message: 42 }) }, alert: /HTTP 500/ },
  // Declared gzip without gzip bytes fails decoding, so res.text() rejects.
  { name: 'an unreadable 2xx body', fulfill: { status: 200, contentType: 'application/json', headers: { 'content-encoding': 'gzip' }, body: 'not-a-valid-gzip-stream' }, alert: /unreadable|empty response|HTTP 200/i },
];
for (const row of responseShapeCases) {
  test(`${row.name} surfaces a typed error state`, async ({ page }) => {
    const errors = collectErrors(page);
    await mockAPI(page);
    await page.route(/\/admin\/api\/v1\/users(\?.*)?$/, (route) => route.fulfill(row.fulfill));
    await open(page, '#/users');
    await expect(page.getByRole('alert')).toContainText(row.alert);
    expect(errors).toEqual([]);
  });
}

test('a 401 with an unreadable body still ends the session', async ({ page }) => {
  await mockAPI(page);
  // Declared gzip without gzip bytes fails decoding: teardown must not depend on reading the body.
  await page.route(/\/admin\/api\/v1\/users(\?.*)?$/, (route) =>
    route.fulfill({ status: 401, contentType: 'application/json', headers: { 'content-encoding': 'gzip' }, body: 'not-a-valid-gzip-stream' }),
  );
  // The shell may never render: the 401 can end the session before the first paint.
  await page.goto('/admin/#/users');
  await expect(page.getByRole('heading', { name: 'Sign in' })).toBeVisible({ timeout: 10_000 });
});

test('a structurally invalid sign-in response fails as invalid instead of hanging', async ({ page }) => {
  await mockAPI(page);
  await page.route(/\/admin\/api\/v1\/session(\?.*)?$/, (route) => {
    if (route.request().method() === 'POST') {
      // 200 with JSON but missing every required session field.
      return json(route, { note: 'not a session' });
    }
    return json(route, { error: 'unauthorized', message: 'Unauthorized' }, 401);
  });

  // The session check answers 401, so the app starts on the login screen.
  await page.goto('/admin/#/');
  await expect(page.getByRole('heading', { name: 'Sign in' })).toBeVisible();
  await page.fill('#identity', 'qa@example.test');
  await page.fill('#password', 'admin-password');
  await page.getByRole('button', { name: 'Sign In' }).click();
  // The malformed payload is rejected as invalid instead of silently authenticating or hanging.
  await expect(page.getByText(/invalid|unexpected/i).first()).toBeVisible();
  await expect(page.getByRole('heading', { name: 'Sign in' })).toBeVisible();
});

test('history request bounds match their query keys for rolling and absolute ranges', async ({ page }) => {
  const api = await mockAPI(page);
  const lastCall = (prefix: string) => api.calls.filter((c) => c.startsWith(prefix)).at(-1)!;
  // Rolling ranges key and request by minute-aligned bounds.
  const expectAligned = (call: string) => {
    const params = new URL(`http://x/${call.slice(4)}`).searchParams;
    for (const key of ['from', 'to']) {
      expect(new Date(params.get(key)!).getSeconds(), `${key} is minute-aligned while rolling`).toBe(0);
      expect(new Date(params.get(key)!).getMilliseconds()).toBe(0);
    }
  };

  await open(page, '#/playback?tab=history');
  await expect.poll(() => api.calls.filter((c) => c.startsWith('GET /history/playbacks?')).length).toBeGreaterThanOrEqual(1);
  expectAligned(lastCall('GET /history/playbacks?'));

  await open(page, `#/playback?tab=history&from=${encodeURIComponent('2026-01-01T10:15:30.500Z')}&to=${encodeURIComponent('2026-01-02T11:45:22.250Z')}`);
  await expect.poll(() => api.calls.filter((c) => c.includes('10%3A15')).length).toBeGreaterThanOrEqual(1);
  // Absolute ranges key and request by the exact bounds instead.
  const absoluteCall = api.calls.filter((c) => c.includes('10%3A15')).at(-1)!;
  expect(absoluteCall).toContain(encodeURIComponent('2026-01-01T10:15:30.500Z'));
  expect(absoluteCall).toContain(encodeURIComponent('2026-01-02T11:45:22.250Z'));

  await open(page, '#/performance?tab=buffer&range=1h');
  await expect.poll(() => api.calls.filter((c) => c.startsWith('GET /history/streams?')).length).toBeGreaterThanOrEqual(1);
  expectAligned(lastCall('GET /history/streams?'));
});

test('confirmation applies the probed draft even when a refetch resyncs a clean form', async ({ page }) => {
  await mockAPI(page);
  await page.clock.install();
  const flow = await mockUpstreamFlow(page);
  await openUpstreamForm(page, flow);

  // Probe the unchanged (clean) configuration and open the confirmation.
  await probeAndOpenModal(page);
  const dialog = page.getByRole('dialog');
  await expect(dialog.locator('#reauth-password')).toBeVisible();

  // A background refetch resyncs the clean form to a configuration the admin never reviewed while the modal waits.
  flow.setConfig('https://emby-c.example.test');
  await page.clock.fastForward(20_000);
  await page.evaluate(() => window.dispatchEvent(new Event('visibilitychange')));
  await expect(page.locator('#emby_base_url')).toHaveValue('https://emby-c.example.test', { timeout: 20_000 });

  await dialog.locator('#reauth-password').fill('admin-password');
  await dialog.getByRole('button', { name: 'Confirm' }).click();
  await expect(page.getByText('Emby connection updated')).toBeVisible({ timeout: 10_000 });
  // The applied body is the probed draft, not the resynced configuration.
  expect(flow.applies.length).toBe(1);
  expect(flow.applies[0].url).toBe('https://emby-a.example.test');
});

test('a delayed apply preserves edits made after the modal closes', async ({ page }) => {
  await mockAPI(page);
  const flow = await mockUpstreamFlow(page);
  await openUpstreamForm(page, flow);

  await page.fill('#emby_base_url', 'https://emby-b.example.test');
  await probeAndOpenModal(page);
  const dialog = page.getByRole('dialog');
  flow.holdApply();
  await confirmReauth(dialog);
  await expect.poll(() => flow.reconfigures(), { timeout: 5_000 }).toBe(1);
  expect(flow.applies.length).toBe(0);

  // Edits made after the modal closes must survive the late success.
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);
  await page.fill('#emby_base_url', 'https://emby-d.example.test');
  flow.releaseApply();
  await expect(page.getByText('Emby connection updated')).toBeVisible({ timeout: 10_000 });
  expect(flow.applies[0].url).toBe('https://emby-b.example.test');
  await expect(page.locator('#emby_base_url')).toHaveValue('https://emby-d.example.test');
  // The consumed password field clears; it was part of the submitted draft.
  await expect(page.locator('#backend_password')).toHaveValue('');
});

async function delayedApplyAcrossSignOut(page: Page, releaseStatus: number) {
  await sessionSwapRoutes(page);
  const flow = await mockUpstreamFlow(page);
  await openUpstreamForm(page, flow);
  await page.fill('#emby_base_url', 'https://emby-b.example.test');
  await probeAndOpenModal(page);
  const dialog = page.getByRole('dialog');
  flow.holdApply(releaseStatus);
  await confirmReauth(dialog);
  // The apply is in flight inside the old session, exactly like a mutation racing a sign-out.
  await expect.poll(() => flow.reconfigures(), { timeout: 5_000 }).toBe(1);

  // Close the modal; the apply continues regardless.
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  await expect(dialog).toHaveCount(0);
  await signOutAndIn(page);
  await expect(page.locator('#emby_base_url')).toHaveValue('https://emby-a.example.test', { timeout: 15_000 });

  // Neither a session teardown nor the retired session's cache/form write may reach the newer session.
  flow.releaseApply();
  await page.waitForTimeout(1500);
  await expect(page.getByRole('heading', { name: 'Sign in' })).toHaveCount(0);
  await expect(page.locator('#emby_base_url')).toHaveValue('https://emby-a.example.test');
  expect(flow.applies.length).toBe(1);
}

// The retired session's late answers belong to it, whatever they say.
const delayedApplyCases = [
  { name: 'a delayed successful apply from the retired session cannot repopulate the new session cache', status: 200 },
  { name: 'a delayed 401 from the retired session cannot clear the newer login', status: 401 },
];
for (const row of delayedApplyCases) {
  test(row.name, async ({ page }) => {
    await delayedApplyAcrossSignOut(page, row.status);
  });
}

// The previous detail answer re-arms the query's timer asynchronously, so let
// it settle before jumping and then wait for the route to answer `wanted` times.
async function clockNextDetailAnswer(page: Page, calls: () => number, wanted: number, stepMs: number) {
  await page.waitForTimeout(50);
  await page.clock.fastForward(stepMs);
  await expect.poll(calls).toBe(wanted);
}

test('Buffer stops after eight unavailable detail responses and recovers on Retry', async ({ page }) => {
  await mockAPI(page);
  await page.clock.install();
  let answers = 0;
  let available = false;
  const unavailable = { id: 'episode-6', source_ref: SOURCE, status: 'unavailable' };
  await page.route('**/admin/api/v1/media/items?**', (route) =>
    json(route, { items: [available ? summaryOf(episode) : unavailable] }),
  );
  await page.route(/\/admin\/api\/v1\/media\/items\/episode-6(\?.*)?$/, (route) => {
    answers++;
    return json(route, available ? episode : unavailable);
  });

  await open(page, `#/performance?tab=buffer&stream=boot-qa:42&media=episode-6&media_source=${SOURCE}`);
  const dialog = page.getByRole('dialog');
  await expect.poll(() => answers).toBe(1);
  await expect(dialog.getByRole('heading', { name: '#episode-6' })).toBeVisible();
  await expect(dialog.getByText(/Retrying automatically/)).toBeVisible();

  // The initial answer plus seven automatic refetches spend the budget.
  for (let call = 2; call <= 8; call++) await clockNextDetailAnswer(page, () => answers, call, 4_000);
  expect(answers).toBe(8);

  // The endless spinner is gone: control returns to the reader.
  const retry = dialog.getByRole('button', { name: /^(Retry|重试)$/ });
  await expect(retry).toBeVisible();
  await expect(dialog.getByText(/Retrying automatically/)).toHaveCount(0);
  await expect(dialog).toHaveCount(1);
  await page.clock.fastForward(30_000);
  await page.waitForTimeout(150);
  expect(answers).toBe(8);

  // One manual retry fetches a usable answer and replaces the bare id in place.
  await page.evaluate(() => ((window as any).__e2eMediaSheetSameDocument = true));
  available = true;
  await retry.click();
  await expect.poll(() => answers).toBe(9);
  await expect(dialog.getByRole('heading', { name: 'The Signal' })).toBeVisible();
  await expect(dialog.getByText('A distress call pulls the crew off course.')).toBeVisible();
  await expect(dialog.getByText('1920×1080')).toBeVisible();
  await expect(dialog.getByRole('button', { name: /^(Retry|重试)$/ })).toHaveCount(0);
  expect(await page.evaluate(() => (window as any).__e2eMediaSheetSameDocument)).toBe(true);
  await expect(page).toHaveURL(/media=episode-6/);
});

test('a 503 refresh keeps the shown detail and the manual Retry recovers in place', async ({ page }) => {
  await mockAPI(page);
  await page.clock.install();
  let answers = 0;
  let failing = false;
  let overview = 'A distress call pulls the crew off course.';
  await page.route(/\/admin\/api\/v1\/media\/items\/episode-6(\?.*)?$/, (route) => {
    answers++;
    if (failing) return json(route, { error: 'upstream_unavailable', message: 'Emby is unavailable' }, 503);
    return json(route, { ...episode, overview });
  });

  await open(page, `#/playback?tab=now&media=episode-6&media_source=${SOURCE}`);
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByRole('heading', { name: 'The Signal' })).toBeVisible();
  await expect(dialog.getByText(overview)).toBeVisible();
  expect(answers).toBe(1);

  // Let the detail TTL lapse, then reopen: the refresh is interrupted by 503.
  await page.clock.fastForward(61_000);
  expect(answers).toBe(1);
  await dialog.getByRole('button', { name: 'Close' }).click();
  await expect(dialog).toHaveCount(0);
  failing = true;
  await page.getByRole('button', { name: 'View media: The Signal' }).click();
  // The shared 5xx policy retries twice before surfacing the error.
  await clockNextDetailAnswer(page, () => answers, 3, 1_000);
  await clockNextDetailAnswer(page, () => answers, 4, 2_000);

  // The failed refresh keeps what was already shown and offers a retry.
  const retry = dialog.getByRole('button', { name: /^(Retry|重试)$/ });
  await expect(dialog.getByRole('alert')).toBeVisible();
  await expect(retry).toBeVisible();
  await expect(dialog.getByRole('heading', { name: 'The Signal' })).toBeVisible();
  await expect(dialog.getByText(overview)).toBeVisible();

  // Recovery replaces the stale detail in place; nothing reloads.
  await page.evaluate(() => ((window as any).__e2eDetailRefreshSameDocument = true));
  failing = false;
  overview = 'The crew picked up a signal.';
  await retry.click();
  await expect.poll(() => answers).toBe(5);
  await expect(dialog.getByText(overview)).toBeVisible();
  await expect(dialog.getByRole('alert')).toHaveCount(0);
  expect(await page.evaluate(() => (window as any).__e2eDetailRefreshSameDocument)).toBe(true);
});
