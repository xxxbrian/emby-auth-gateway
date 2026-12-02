# ADR 0006: Persisted Admin History and the 0.12.6 Schema Transition

## Status

Accepted (0.12.6). The schema transition closed in 0.13.0.

## Context

Admin metrics lived only in memory (ADR 0001 "Series live in memory only";
ADR 0003 non-goal "persistent telemetry"). Every restart erased trends, the
24-hour cap made weekly or monthly questions unanswerable, and playback events
are pruned after six hours, so "who watched what last week" had no answer.

The schema had been frozen (`pbschema.Ensure` initializes a pristine database
or exact-validates; existing databases are never migrated) because a long chain
of migration files had become error-prone to maintain.

## Decision

### Durable history (supersedes the two in-memory-only clauses above)

`internal/history` persists three PocketBase collections:

| Collection | Row | Default retention |
|---|---|---|
| `metric_rollups` | one closed minute (`1m`) or hour (`1h`): request/error/byte counters, peak 1 s bandwidth, upstream latency, playback/session/transfer/transcode peaks, media-buffer peaks | `1m` 30 days, `1h` forever |
| `playback_sessions` | one observed playback, first to last report, with play method, position, runtime and attributed bytes | forever |
| `media_streams` | one completed buffered media stream (the ADR 0003 completion DTO) | 90 days |

Retention is configurable with `GATEWAY_ADMIN_HISTORY_{MINUTE,HOUR,PLAYBACK,STREAM}_DAYS`
(`0` keeps rows forever).

The `Recorder` runs on its own goroutine, composed only in `cmd/gateway`. Every
10 s it reads telemetry snapshots (`MinuteSample`, active playbacks/transfers,
`MediaBufferCompletionsAfter`) and writes rows. Observation stays one-way: the
recorder never feeds telemetry, buffering or proxying; write failures are
logged, counted in `/history/status`, and dropped. Hour rollups and retention
run every 10 minutes.

`history.Reader` serves bounded queries: `/history/metrics` returns columnar
series with an automatic step (≤ 360 points; minute rows inside minute
retention, hour rows beyond it), `null` for minutes with no row so restarts and
downtime appear as gaps, plus boot markers.

### Live feed

`/live` (SSE, 2 s) carries the current snapshot without chart series plus
active playbacks and transfers. It touches the admin session each frame and
re-validates the superuser token every minute. Charts never poll in-memory
series; they read `/history/metrics`. The API rate limit is 600/min/session.

### Schema transition (0.12.6 → 0.13.0)

0.12.6 was the transitional release. Its `Ensure` accepted exactly four
states: pristine (initialize all collections), complete current schema
(validate), **exact v0.6.0-final schema without any history collection** (take
a PocketBase backup named `pre-0-12-6-schema-*.zip`, then add the three
collections and validate in one transaction), and everything else (fail
closed). A failed backup refused the upgrade.

0.13.0 removed the legacy state, the upgrade step and the v0.6.0-final
fixture. A database that has every pre-0.12.6 collection and no history
collection is now refused with an `ErrUnsupportedSchema` that says to start
v0.12.6 once, then 0.13.x; it is never written. The 0.12.6 database fixture
(`cmd/gateway/testdata/v0126`) stays pinned byte for byte as the previous
pinned fixture for the next transition.

This process is the rule for any future schema change: one transitional
release with a single upgrade step from the previous pinned fixture, then a
release that removes it. There is never a migration chain.

## Consequences

- Trends survive restarts and cover months; `/_/` shows the history tables.
- Disk use is bounded: about 43 k minute rows per 30 days, 8.8 k hour rows per year.
- Playback history depends on clients sending playback reports, and attributed
  bytes are sampled every 10 s (the tail of a transfer may be missed).
- Media stream history exists only while media buffering is enabled.
