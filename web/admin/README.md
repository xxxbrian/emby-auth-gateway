# Gateway admin

Svelte 5 single-page app embedded into the gateway binary under `/admin`.

- `npm ci` – install
- `npm run check` – type and template checks
- `npm run build` – writes `../../internal/adminui/dist` (committed; rebuild the Go binary afterwards)
- `ADMIN_DEV_GATEWAY=http://127.0.0.1:18090 npx vite` – hot-reload dev server proxying API calls to a running gateway
- `bash scripts/run-admin-e2e.sh` – build everything and run the Playwright suite against a fresh gateway

Layout: `src/pages` (one file per section), `src/lib/components` (ui, charts, media, layout),
`src/lib/i18n` (English built in; Chinese loaded on demand), `src/lib/api` (client, types, query client),
`src/lib/media.svelte.ts` (batched media lookups in the shared TanStack Query cache),
`src/lib/live.svelte.ts` (SSE feed), `src/lib/time.svelte.ts` (shared time range).
