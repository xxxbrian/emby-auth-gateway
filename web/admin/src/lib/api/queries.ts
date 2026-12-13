import { QueryClient, keepPreviousData } from '@tanstack/svelte-query';
import { ApiError, api, onSessionEnd } from './client.svelte';
import type { MetricsResult } from './types';

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 15_000,
      gcTime: 5 * 60_000,
      refetchOnWindowFocus: true,
      refetchIntervalInBackground: false,
      placeholderData: keepPreviousData,
      retry: (count, err) => {
        if (err instanceof ApiError && (err.status < 500 || err.status === 501)) return err.status === 429 && count < 2;
        return count < 2;
      },
      retryDelay: (n) => Math.min(8000, 800 * 2 ** n),
    },
  },
});

onSessionEnd(() => {
  void queryClient.cancelQueries();
  queryClient.clear();
});

/** Keep the first occurrence when a record moves across a page boundary. */
export function uniquePageItems<T extends { id: string }>(pages: { items: T[] }[] = []): T[] {
  const byID = new Map<string, T>();
  for (const page of pages) {
    for (const item of page.items) {
      if (!byID.has(item.id)) byID.set(item.id, item);
    }
  }
  return Array.from(byID.values());
}

/** Minute-aligned ISO bucket key so rolling ranges share cache entries cleanly. */
export function minuteBucket(d: Date | null | undefined, round: 'floor' | 'ceil' = 'floor'): string {
  if (!d) return '';
  const ms = d.getTime();
  const aligned = (round === 'ceil' ? Math.ceil(ms / 60_000) : Math.floor(ms / 60_000)) * 60_000;
  return new Date(aligned).toISOString();
}

/** History metrics for an absolute window (minute-aligned for cache reuse). */
export function metricsQuery(from: Date, to: Date) {
  const f = minuteBucket(from, 'floor');
  const tt = minuteBucket(to, 'ceil');
  return {
    queryKey: ['history', 'metrics', f, tt],
    queryFn: ({ signal }: { signal: AbortSignal }) => api<MetricsResult>('/history/metrics', { query: { from: f, to: tt }, signal }),
  };
}
