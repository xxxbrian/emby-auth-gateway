<script lang="ts">
  import Badge, { type Tone } from '../ui/Badge.svelte';
  import type { Waits } from '../../api/types';
  import { ms } from '../../format';
  import { t } from '../../i18n/index.svelte';
  import { stalls, type StallKind } from './streams';
  let { waits }: { waits: Waits | null | undefined } = $props();
  const tone: Record<StallKind, Tone> = { upstream: 'warning', starved: 'warning', memory: 'serious', client: 'neutral', closing: 'critical' };
</script>

{#each stalls(waits) as s (s.kind)}
  <Badge tone={tone[s.kind]}>{t(`stall.${s.kind}` as 'stall.upstream', { time: ms(s.ms) })}</Badge>
{/each}
