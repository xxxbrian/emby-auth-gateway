// Wire types for /admin/api/v1. Times are RFC3339 strings; ticks are Emby
// 100ns units (10,000,000 per second); *_bytes are bytes; mbps is 10^6 bit/s.

export interface Session {
  csrf: string;
  superuser_id: string;
  email: string;
  created?: string;
  last_seen?: string;
  expires_at: string;
}

export interface ReauthResponse extends Session {
  reauth_ticket: string;
}

export type Health = 'disabled' | 'idle' | 'healthy' | 'warning' | 'critical';

export interface UpstreamStatus {
  last_ok_at?: string;
  last_error_at?: string;
  last_status_class?: string;
  last_error_kind?: string;
  last_latency_ms?: number;
  auth_state: 'unknown' | 'healthy' | 'failing';
  last_auth_at?: string;
  last_auth_error?: string;
}

export interface MediaBufferAggregate {
  enabled: boolean;
  health: Health;
  health_reasons: string[];
  hard_budget_bytes: number;
  allocated_bytes: number;
  owned_bytes: number;
  free_bytes: number;
  unallocated_optional_bytes: number;
  private_base_bytes: number;
  queued_bytes: number;
  writing_bytes: number;
  active_requests: number;
  base_only_requests: number;
  indebted_requests: number;
  request_debt_bytes: number;
  buffer_acquire_count: number;
  pool_contention_count: number;
  consumer_starvation_count: number;
  upstream_stall_count: number;
  downstream_stall_count: number;
  close_join_stall_count: number;
  warning_streams: number;
  critical_streams: number;
  completion_drops: number;
  observed_active_requests: number;
  unobserved_active_requests: number;
  live_registration_drops: number;
  observation_completeness: 'complete' | 'limited' | 'unavailable';
}

export interface TranscodeAggregate {
  enabled: boolean;
  ffmpeg_version: string;
  worker_limit: number;
  running: number;
  queued: number;
  ready: number;
  preparing: number;
  failed: number;
  cache_bytes: number;
  cache_budget_bytes: number;
  reserved_bytes: number;
  pinned_bytes: number;
  cache_hits: number;
  cache_misses: number;
  cache_evictions: number;
}

export interface Overview {
  ts: string;
  boot_id: string;
  uptime_sec: number;
  upstream: UpstreamStatus;
  capacity: { active_playbacks: number; active_media_transfers: number; active_sessions: number; reject_rate_5m: number; rejects_5m: number };
  traffic: { rps: number; mbps_in: number; mbps_out: number; error_rate_15m: number };
  reliability: { userdata_write_fail_5m: number; overlay_fail_5m: number; telemetry_drops: number };
  runtime: { goroutines: number; heap_bytes: number };
  media_buffer: MediaBufferAggregate;
  transcoding?: TranscodeAggregate;
}

export interface Playback {
  source_ref?: string;
  transcoding?: { boot_id: string; job_id: string };
  session_id: string;
  user_id: string;
  username: string;
  device: string;
  item_id: string;
  item_name?: string;
  position_ticks: number;
  runtime_ticks?: number;
  play_method?: 'DirectPlay' | 'DirectStream' | 'Transcode';
  is_paused: boolean;
  last_seen: string;
  started_at: string;
}

export interface Transfer {
  session_id: string;
  user_id: string;
  username: string;
  device: string;
  item_id: string;
  source_ref: string;
  media_mode: string;
  bytes_in: number;
  bytes_out: number;
  started_at: string;
  last_seen: string;
  media_buffer: { boot_id: string; stream_id: string } | null;
}

export interface LiveFrame {
  overview: Overview;
  playbacks: Playback[];
  transfers: Transfer[];
}

// ---- history ----

export interface MetricsResult {
  from: string;
  to: string;
  step_seconds: number;
  resolution: '1m' | '1h';
  t: number[];
  series: Record<string, (number | null)[]>;
  totals: {
    covered_minutes: number;
    requests: number;
    errors: number;
    rejects: number;
    bytes_in: number;
    bytes_out: number;
    upstream_requests: number;
    upstream_errors: number;
    upstream_latency_avg_ms: number;
    upstream_latency_max_ms: number;
    playbacks_peak: number;
    mbps_out_peak: number;
    buffer_warning_peak: number;
    buffer_critical_peak: number;
  };
  // Each marker names the resolution its time came from: '1h' marks an hour
  // row, so the restart happened somewhere inside that hour.
  boots: { t: number; boot_id: string; resolution: '1m' | '1h' }[];
  earliest?: string;
}

export interface HistoryPlayback {
  id: string;
  user_id: string;
  username: string;
  device: string;
  item_id: string;
  item_name: string;
  source_ref: string;
  play_method: string;
  audio_conversion: boolean;
  started_at: string;
  last_seen_at: string;
  ended_at: string | null;
  end_reason: '' | 'ended' | 'interrupted';
  active: boolean;
  start_position_ticks: number;
  position_ticks: number;
  runtime_ticks: number;
  bytes_out: number;
  paused: boolean;
  boot_id: string;
}

export type WaitName = 'buffer_acquire' | 'pool_contention' | 'consumer_starvation' | 'upstream_stall' | 'downstream_stall' | 'close_join_stall';
export type Waits = Partial<Record<WaitName, { total: number; max: number }>>;

export interface HistoryStream {
  id: string;
  boot_id: string;
  stream_id: string;
  user_id: string;
  username: string;
  device: string;
  item_id: string;
  source_ref: string;
  media_mode: string;
  outcome: string;
  started_at: string | null;
  completed_at: string;
  duration_ms: number;
  bytes_read: number;
  bytes_written: number;
  peak_owned_bytes: number;
  peak_debt_bytes: number;
  peak_queued_bytes: number;
  peak_writing_bytes: number;
  waits_ms: Waits;
  invariant_observed: boolean;
}

export interface Page<T> {
  items: T[];
  next_cursor: string;
  has_more: boolean;
}

export interface PlaybackDetail {
  playback: HistoryPlayback;
  streams: HistoryStream[];
}

export interface SummaryEntry {
  id: string;
  label: string;
  source_ref?: string;
  playbacks: number;
  span_seconds: number;
}

export interface PlaybackSummary {
  playbacks: number;
  users: number;
  items: number;
  span_seconds: number;
  bytes_out: number;
  top_users: SummaryEntry[];
  top_items: SummaryEntry[];
}

export interface HistoryStatus {
  running: boolean;
  boot_id: string;
  started_at: string;
  last_minute?: string;
  last_maintenance_at?: string;
  last_error?: string;
  last_error_at?: string;
  write_errors: number;
  stream_gaps: number;
  retention: { minute_days: number; hour_days: number; playback_days: number; stream_days: number };
}

// ---- media buffer (live) ----

export interface BufferStream {
  boot_id: string;
  stream_id: string;
  transfer_id: string | null;
  user_id: string | null;
  username: string | null;
  device: string | null;
  item_id: string | null;
  source_ref: string | null;
  media_mode: string;
  state: 'starting' | 'active' | 'closing';
  producer_state: 'idle' | 'reading_base' | 'reading_optional' | 'waiting_for_buffer' | 'done';
  consumer_state: 'idle' | 'waiting_for_data' | 'writing' | 'done';
  allocation_blocker: 'none' | 'pool_exhausted' | 'at_target' | 'debt';
  target_bytes: number;
  owned_bytes: number;
  debt_bytes: number;
  private_base_bytes: number;
  queued_bytes: number;
  writing_bytes: number;
  bytes_read: number;
  bytes_written: number;
  wait_condition: 'none' | WaitName;
  wait_started_at: string | null;
  wait_duration_ms: number;
  health: Health;
  health_reasons: string[];
  started_at: string;
  age_ms: number;
}

export interface BufferStreamsPage {
  boot_id: string;
  items: BufferStream[];
  next_cursor: string;
  has_more: boolean;
  observation_completeness: string;
}

// ---- users & sessions ----

export interface User {
  id: string;
  username: string;
  email?: string;
  synthetic_user_id: string;
  enabled: boolean;
  created: string;
  updated: string;
}

export interface CreateUserInput {
  username: string;
  password: string;
  synthetic_user_id?: string;
}

export interface ClientSession {
  id: string;
  gateway_user_id: string;
  gateway_username?: string;
  synthetic_user_id?: string;
  client?: string;
  device?: string;
  device_id?: string;
  version?: string;
  remote_ip?: string;
  expires_at: string;
  revoked_at?: string;
  created: string;
  active: boolean;
}

// The active count covers the full user scope, even on a filtered page.
interface DirectoryPage<T> extends Page<T> {
  total: number;
  active_count: number;
}

export interface UserRow extends User {
  active_sessions: number;
}

export interface UsersPage extends DirectoryPage<UserRow> {
  user_count: number;
}

export type SessionsPage = DirectoryPage<ClientSession>;

export interface UserMediaRow {
  id: string;
  item_id: string;
  item_name: string;
  item_type: string;
  series_name: string;
  season_number: number | null;
  episode_number: number | null;
  runtime_ticks: number;
  position_ticks: number;
  played: boolean;
  is_favorite: boolean;
  last_played_at: string | null;
  updated_at: string;
  orphaned: boolean;
  source_ref?: string;
  metadata_status?: string;
}

// ---- media catalogue ----

export interface MediaItem {
  id: string;
  source_ref: string;
  status: 'available' | 'missing' | 'unavailable' | 'source_changed';
  stale?: boolean;
  fetched_at?: string;
  type?: string;
  name?: string;
  series_name?: string;
  series_id?: string;
  season_number?: number;
  episode_number?: number;
  production_year?: number;
  runtime_ticks?: number;
  image?: string;
  overview?: string;
  genres?: string[];
  community_rating?: number;
  official_rating?: string;
  container?: string;
  media_streams?: { type: string; codec?: string; language?: string; title?: string; width?: number; height?: number; channels?: number; is_default?: boolean; is_external?: boolean }[];
}

// ---- transcoding ----

export interface TranscodeJob {
  source_ref?: string;
  playback_id: string;
  id: string;
  user_id: string;
  username: string;
  device: string;
  item_id: string;
  item_name: string;
  source_name: string;
  audio_source: string;
  audio_source_channels: number;
  audio_output: string;
  audio_output_channels: number;
  video_codec: string;
  video_mode: string;
  reason: string;
  state: 'preparing' | 'queued' | 'ready' | 'producing' | 'failed' | 'stopped';
  failure: string;
  position_ticks: number | null;
  position_at: string | null;
  paused: boolean | null;
  requested_ticks: number;
  produced_ticks: number;
  duration_ticks: number;
  runs: number;
  speed: number | null;
  rss_bytes: number | null;
  cpu_percent: number | null;
  cache_bytes: number;
  cached_segments: number;
  ranges: { start_ticks: number; end_ticks: number }[];
  ranges_truncated: boolean;
  created_at: string;
  last_seen: string;
}

export interface TranscodeJobs {
  boot_id: string;
  at: string;
  aggregate: TranscodeAggregate;
  items: TranscodeJob[];
  next_cursor: string;
}

// ---- subtitles ----

export interface SubtitleTrack {
  index: number;
  language: string;
  name: string;
  state: string;
  format?: string;
  bytes: number;
  cues: number;
  reason?: string;
}

export interface SubtitleJob {
  id: string;
  item_id: string;
  source_id: string;
  source_name: string;
  source_size: number;
  state: string;
  created_at: string;
  updated_at: string;
  viewers: number;
  tracks: SubtitleTrack[];
}

export interface SubtitleSnapshot {
  enabled: boolean;
  reason?: string;
  pending_tracks: number;
  ready_tracks: number;
  boot_id: string;
  workers: number;
  active: number;
  cache_bytes: number;
  cache_budget: number;
  grants: number;
  jobs: SubtitleJob[];
  total_jobs: number;
  next_cursor: string;
}

// ---- audit ----

export interface AuditRecord {
  id: string;
  gateway_user_id?: string;
  synthetic_user_id?: string;
  event: string;
  message?: string;
  method?: string;
  path?: string;
  status?: number;
  remote_ip?: string;
  created: string;
  error_kind?: string;
  direction?: 'upstream' | 'downstream';
  bytes_transferred?: number;
  duration_ms?: number;
  upstream_status?: number;
  response_committed: boolean;
  is_error: boolean;
  severity: 'info' | 'warning' | 'error';
}

export interface AuditPage extends Page<AuditRecord> {
  from: string;
  to: string;
}

// ---- system ----

export interface SystemInfo {
  version: string;
  boot_id: string;
  started_at: string;
  uptime_sec: number;
  goroutines: number;
  heap_bytes: number;
  go_version: string;
}

export interface Upstream {
  configured: boolean;
  key?: string;
  server_id?: string;
  server_name?: string;
  server_version?: string;
  version_checked_at?: string;
  backend_username?: string;
  password_set: boolean;
  token_set: boolean;
  backend_user_id?: string;
  token_updated_at?: string;
  last_login_at?: string;
  last_login_error?: string;
  backend_user_agent?: string;
  backend_authorization_client?: string;
  backend_authorization_device?: string;
  backend_authorization_version?: string;
  backend_authorization_device_id?: string;
  auth_generation_set: boolean;
  base_url?: string;
  endpoint_key?: string;
  endpoint_active?: boolean;
}

export interface ProbeResult {
  server_id: string;
  server_name: string;
  server_version: string;
  backend_user_id: string;
  latency_ms: number;
}

export interface Endpoint {
  id: string;
  key: string;
  base_url: string;
  enabled: boolean;
  is_default: boolean;
  websocket_capable: boolean;
  websocket_probed_at?: string;
  websocket_probe_error?: string;
  updated: string;
}

export interface RouteRule {
  id: string;
  method?: string;
  path: string;
  transport?: '' | 'websocket';
  target: string;
  priority: number;
  enabled: boolean;
  reason?: string;
  updated: string;
}

export interface PathPolicy {
  id: string;
  method: string;
  path: string;
  action: 'allow' | 'deny';
  reason: string;
  priority: number;
  enabled: boolean;
  updated: string;
}

export interface PolicyDecision {
  allowed: boolean;
  action: string;
  policy_id: string;
  reason: string;
}
