import type { BufferStream, MediaBufferAggregate } from '../../lib/api/types';
import type { Tone } from '../../lib/components/ui/Badge.svelte';
import { t } from '../../lib/i18n/index.svelte';
import { ms } from '../../lib/format';
import { isThresholdWait } from '../../lib/components/media/streams';

export function healthTone(h: string): Tone {
  return h === 'critical' ? 'critical' : h === 'warning' ? 'warning' : h === 'healthy' ? 'good' : 'neutral';
}

/** One sentence answering "is buffering OK, and if not, who is slow?". */
export function bufferSummary(a: MediaBufferAggregate, listed = 0): { tone: Tone; title: string; lines: string[] } {
  if (!a.enabled) return { tone: 'neutral', title: t('buffer.summary.disabled'), lines: [t('buffer.summary.disabled_body')] };
  const active = Math.max(a.active_requests, listed);
  if (active === 0) return { tone: 'neutral', title: t('buffer.summary.idle'), lines: [] };
  const lines: string[] = [];
  if (a.upstream_stall_count) lines.push(t('buffer.reason.upstream_stall', { n: a.upstream_stall_count }));
  if (a.consumer_starvation_count) lines.push(t('buffer.reason.consumer_starvation', { n: a.consumer_starvation_count }));
  if (a.downstream_stall_count) lines.push(t('buffer.reason.downstream_stall', { n: a.downstream_stall_count }));
  if (a.pool_contention_count) lines.push(t('buffer.reason.pool_contention', { n: a.pool_contention_count }));
  if (a.close_join_stall_count) lines.push(t('buffer.reason.close_join_stall', { n: a.close_join_stall_count }));
  if (a.health === 'healthy' || a.health === 'idle' || !lines.length) return { tone: 'good', title: t('buffer.summary.healthy', { n: active }), lines };
  return { tone: healthTone(a.health), title: t('buffer.summary.issues', { n: a.warning_streams + a.critical_streams, total: active }), lines };
}

/** Plain-language state of one stream: who is waiting for whom. Waits
 * shorter than their threshold are ordinary reads and writes. */
export function streamState(s: BufferStream): { text: string; side: 'upstream' | 'gateway' | 'client' | null; tone: Tone } {
  const waited = s.wait_duration_ms ? ` · ${ms(s.wait_duration_ms)}` : '';
  const condition = s.health !== 'healthy' || isThresholdWait(s.wait_condition, s.wait_duration_ms) ? s.wait_condition : 'none';
  switch (condition) {
    case 'upstream_stall':
      return { text: t('stream.state.upstream_stall') + waited, side: 'upstream', tone: healthTone(s.health) };
    case 'consumer_starvation':
      return { text: t('stream.state.consumer_starvation') + waited, side: 'upstream', tone: healthTone(s.health) };
    case 'downstream_stall':
      return { text: t('stream.state.downstream_stall') + waited, side: 'client', tone: healthTone(s.health) };
    case 'pool_contention':
    case 'buffer_acquire':
      return { text: t('stream.state.memory') + waited, side: 'gateway', tone: healthTone(s.health) };
    case 'close_join_stall':
      return { text: t('stream.state.closing') + waited, side: 'gateway', tone: 'critical' };
  }
  if (s.state === 'starting') return { text: t('stream.state.starting'), side: null, tone: 'neutral' };
  if (s.state === 'closing') return { text: t('stream.state.finishing'), side: null, tone: 'neutral' };
  if (s.producer_state === 'waiting_for_buffer' && s.allocation_blocker === 'at_target') return { text: t('stream.state.full'), side: null, tone: 'good' };
  return { text: t('stream.state.flowing'), side: null, tone: 'good' };
}

/** How full this stream's queue is relative to its allowance. */
export function fill(s: BufferStream): number {
  const allowance = s.private_base_bytes + s.target_bytes;
  return allowance > 0 ? Math.min(1, s.queued_bytes / allowance) : 0;
}
