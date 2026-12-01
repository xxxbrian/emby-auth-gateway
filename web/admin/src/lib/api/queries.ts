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

onSessionEnd(() => queryClient.clear());

/** History metrics for an absolute window (minute-aligned for cache reuse). */
export function metricsQuery(from: Date, to: Date) {
  const f = new Date(Math.floor(from.getTime() / 60_000) * 60_000).toISOString();
  const tt = new Date(Math.ceil(to.getTime() / 60_000) * 60_000).toISOString();
  return {
    queryKey: ['history', 'metrics', f, tt],
    queryFn: ({ signal }: { signal: AbortSignal }) => api<MetricsResult>('/history/metrics', { query: { from: f, to: tt }, signal }),
  };
}
