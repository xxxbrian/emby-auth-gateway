<script lang="ts">
  import Badge from '../ui/Badge.svelte';
  import { tx } from '../../i18n/index.svelte';
  import { humanize } from '../../format';
  import { outcomeTone } from './streams';
  let { outcome, invariant = false }: { outcome: string; invariant?: boolean } = $props();
</script>

<Badge tone={outcomeTone(outcome, invariant)} dot>{tx(`outcome.${invariant ? 'invariant_error' : outcome}`, humanize(outcome))}</Badge>
