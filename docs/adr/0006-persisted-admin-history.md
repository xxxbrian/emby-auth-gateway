# ADR 0006: Persisted Admin History and the 0.12.6 Schema Transition

## Status

Accepted (0.12.6). The first schema transition closed in 0.13.0.
The second transition opened in 0.13.3 and closes in 0.13.4.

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
| `metric_rollups` | one minute (`1m`) or closed hour (`1h`): request/error/byte counters, peak 1 s bandwidth, upstream latency, playback/session/transfer/transcode peaks, media-buffer peaks | `1m` 30 days, `1h` forever |
| `playback_sessions` | one observed playback, first to last report, with play method, position, runtime and attributed bytes | forever |
| `media_streams` | one completed buffered media stream that is a problem (the ADR 0003 completion DTO; see below) | 90 days |

Retention is configurable with `GATEWAY_ADMIN_HISTORY_{MINUTE,HOUR,PLAYBACK,STREAM}_DAYS`
(`0` keeps rows forever).

The `Recorder` runs on its own goroutine, composed only in `cmd/gateway`. Every
10 s it reads telemetry snapshots (`MinuteSample`, active playbacks/transfers,
`MediaBufferCompletionsAfter`) and writes that cycle's minute, playback and
stream rows in a context-bound transaction on PocketBase's writer. The
recorder reads telemetry one-way. A rollback leaves minutes and playbacks
pending and the completion cursor at its last commit. Bounded queues and
retained samples limit retries. `/history/status` counts write errors and gaps.
Hour rollups and retention run in that same transaction when due every 10
minutes. A late minute written for a retained hour refolds that hour.
Gateway session and audit retention queries belong to `internal/pbstore`.
`cmd/gateway` schedules those jobs and joins any active run during shutdown.

On shutdown the gateway ends work admission, joins its producers and drains
the telemetry queue before the recorder runs one final bounded transaction.
That cycle includes the final handoffs, dirty playbacks and the current partial
minute. If the next boot writes that minute, counters add, peaks take the
maximum and the bucket counts as one covered minute.

### Revisions in 0.13.0

Counters. `requests` counts client requests: the gateway emits exactly one
request observation per `/emby` request when its handler finishes, with the
final status class, including unauthenticated and rejected requests. `errors`
counts requests answered 5xx or failed after the response was committed; a
request the client abandoned is not an error. Upstream attempts, backend auth
refreshes, logins and capacity rejects no longer add to `requests`/`errors`
(they keep `upstream_*`, auth state and `rejects`). `userdata_fails` and
`overlay_fails` count real failed personal-state saves and failed UserData
overlay loads, which also write `userdata_write_failure` / `overlay_failure`
audit events. Rows written by 0.12.6 count events, not requests, so request
and error history has a discontinuity at the 0.13.0 upgrade.

Playbacks. Telemetry hands the recorder the final record of every explicitly
stopped playback and the final byte count of every ended item transfer through
bounded, non-blocking queues (drops are reported in `/history/status`). A
playback shorter than one cycle is therefore recorded with its final position,
bytes sent after the last sample are kept, and an ended playback collects tail
bytes for 30 s. Bytes go to the playback of the same client session and item,
else to the most recently started playback of the same user and item. The
playback duration shown is the session span (first to last report, pauses
included), not time spent watching.

Streams. `media_streams` keeps only problem streams: an invariant, an outcome
other than success, canceled or downstream_error, or one continuous upstream
stall, consumer starvation, pool contention or close-join stall past its ADR
0003 threshold. The same definition filters the stream query. Ordinary streams
are not stored; their bytes still reach their playback through the transfer
that carried them.

`history.Reader` serves bounded queries: `/history/metrics` returns columnar
series with an automatic step (≤ 360 points; minute rows inside minute
retention, hour rows beyond it), `null` for minutes with no row so restarts and
downtime appear as gaps, plus boot markers. Each marker reports the first
observation of a boot in the range and its `resolution`. Each UTC hour with
retained minute rows uses those observations (`1m`). For a full hour in the
range with no remaining minutes, the chart marks the hour's last recorded
boot as approximate (`1h`). The timestamp identifies the start of that hour.
Earlier restarts within the same archived hour cannot be recovered.

### Live feed

`/live` (SSE, 2 s) carries the current snapshot without chart series plus
active playbacks and transfers. Each stream checks and touches its session
before sending data and re-validates the superuser token every minute from
admission. The API builds one serialized frame per interval while authenticated
subscribers are connected. A new subscriber receives the latest frame
immediately, and a subscriber that falls behind resumes at the latest frame.
Each SSE event renews the four-second write deadline, including session
expiry. Request cancellation ends the stream when the gateway stops.
Charts read `/history/metrics`. The API rate limit is 600/min/session.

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

### Schema transition (0.13.3 → 0.13.4)

0.13.3 accepts the exact v0.12.6 application schema from the frozen fixture.
It requires a successful `pre-0-13-3-schema-*.zip` PocketBase backup before
changing any application table. One transaction adds indexes for retention
and admin paging, drops the write-only `playback_events` collection, and
removes `userdata_fails` and `overlay_fails` from `metric_rollups`. The
transaction validates the new schema before committing. UserData failures and
overlay failures remain visible in live reliability counters and audit logs.

Start 0.13.3 once on the existing data directory before starting 0.13.4.
Keep the pre-upgrade archive to restore the database for an earlier binary.

0.13.4 closes the transition: the upgrade step, the backup dispatch and the
legacy validation are removed, and the 0.13.3 schema is frozen as the new
pinned fixture (`cmd/gateway/testdata/v0133`). The fixture was observed being
produced by the tagged v0.13.3 production bootstrap
(`c5a7a2153fe861244c020ce7e3d464f4ce9c447c`): booted on a temporary copy of
the v0.12.6 fixture, it wrote one `pre-0-13-3-schema-*.zip` backup and
upgraded the copy in one transaction, dropping `playback_events` and removing
`userdata_fails` and `overlay_fails` from `metric_rollups`; the frozen result
(VACUUMed) keeps the v0126 collection identities.

0.13.4 refuses an application schema that includes `playback_events`. Mixed
or damaged databases can also carry that collection. The refusal bases its
upgrade guidance on the known installed version. Installations that ran
v0.12.6 through v0.13.2 must start v0.13.3 once, then v0.13.4. Gateway schema
validation is read-only after PocketBase system bootstrap. Refusal during
validation leaves the database untouched and creates no backup. Fresh setup
and exact validation of the current schema are the only successful paths.

## Consequences

- Trends survive restarts and cover months; `/_/` shows the history tables.
- Metric rows are bounded: about 43 k minute rows per 30 days and 8.8 k hour
  rows per year. `media_streams` grows with problem streams only (bounded by
  stream retention); `playback_sessions` grows with playbacks and is kept
  forever by default.
- Each recorder cycle is one SQLite write transaction, so history contends with
  UserData writes once per cycle rather than once per row.
- Playback history depends on clients sending playback reports. Attribution is
  exact for ended transfers and stopped playbacks; only records dropped by a
  full handoff queue are lost, and they are counted.
- Request and error history before 0.13.0 used event counts; compare across
  the upgrade with care.
- Media stream history exists only while media buffering is enabled.
