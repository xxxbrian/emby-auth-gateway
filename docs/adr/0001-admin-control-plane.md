# ADR 0001: Admin Control Plane

## Status

Accepted. Amended by ADR 0006 (0.12.6): metric history is persisted, and the
0.13.0 request-counting and reliability semantics are described there.

## Context

The gateway needs a public superuser management surface for users, sessions, path
policies, upstream reconfiguration, and live operational metrics. The core product
remains the Go Emby auth gateway. PocketBase Admin UI is not a suitable primary
ops surface. Schema is 0.7 canonical/exact-validate with no application migrations.

## Decision

### Surface

- Mount a dedicated control plane under `/admin`.
- JSON API under `/admin/api/v1`.
- Svelte SPA embedded via `go:embed` under `/admin` (except reserved routes).
- Keep Emby routes under `/emby` and PocketBase under `/_/` + `/api`.

### Route exceptions

- `/admin/service/registration/*` remains the Emby Web compatibility subtree.
- Always reserve it: registration handler when Web is ready, deliberate 404 otherwise.
- SPA fallback must never capture that subtree.

### Auth

- Only PocketBase superusers may access admin APIs.
- Browser never persists PB superuser JWT.
- Login uses official PB superuser auth (including MFA), then immediately exchanges
  the JWT for an opaque admin session via `POST /admin/api/v1/session`.
- Server stores session id → PB JWT in memory only.
- Cookie: `__Secure-eag_admin_session`, `Secure`, `HttpOnly`, `SameSite=Strict`,
  `Path=/admin`, absolute 8h, idle 30m.
- The admin API enforces PocketBase's `SuperuserIPs` policy using `RealIP()`.
- Writes require CSRF token + same-origin checks: `Origin` must equal the
  current request origin (`scheme://Host`, honoring forwarded host and scheme
  when PocketBase trusted proxy headers are configured),
  or when `Origin` is absent `Sec-Fetch-Site: same-origin` is required.
  Logout takes the same-origin check too (since 0.13.0), so a cross-site POST
  cannot clear the cookie.
- Strict CSP; HTML/JSON/SSE are `Cache-Control: private, no-store`.

### Errors (since 0.13.0)

The API is private to the bundled SPA. Every error response has one shape,
`{"error": code, "message": text, "data": {...}}`, written by one middleware
from one classifier: `error` is a stable machine code, `message` is safe to
show an admin, and `data` (field validation errors) appears only when present.
Statuses: 400 for input the caller can fix, 401/403 for session, CSRF and
origin failures, 404 when the record does not exist, 409 for conflicts and
stale optimistic-concurrency tokens, 429 for rate limits, 502
(`upstream_probe_failed`) for upstream transport failures and invalid probe
responses, 503 for query timeouts and unavailable subsystems, and 500 for
everything else, whose details stay in the server log.

### Enablement

- Admin control plane is always mounted (no feature flag).
- No fixed `GATEWAY_ADMIN_ORIGIN` / `GATEWAY_PUBLIC_URL` is required to mount
  admin; CSRF is evaluated per request against the inbound Host.
- Telemetry may run independently; telemetry failure never blocks gateway start.

### Isolation

- Request, auth, and playback events use `observe.Event` and the non-blocking
  `observe.Emitter.TryEmit`. The telemetry registry consumes this queue and
  owns the live projections and samples.
- Full queue increments drop counters and never changes proxy responses.
- Request counts are recorded at the `/emby` handler boundary.
- Gateway media adapters use telemetry's byte meter, transfer handles and
  bounded media-buffer providers under ADR 0003. The controller and media
  admission decide from their own state under ADRs 0002 and 0004.
- Admin record reads use bounded queries owned by `adminquery`.
- Shared domain vocabulary, validation, errors and playback predicates live in
  `internal/domain` (no gateway, PocketBase, media or Admin runtime imports),
  depended on by `gateway`, `pbstore`, `controlplane` and `pbsetup`.
- `cmd/gateway` composes these dependencies and owns the server runtime.
  It stops request and background admission and cancels their work
  before PocketBase's HTTP shutdown hook. It joins requests, the shared live
  frame producer, and admin and media workers, drains audits and telemetry, and
  flushes history before PocketBase closes the DB. A missed join returns an
  error and leaves PocketBase open.
  The same owner releases the Emby Web directory and any other resources
  acquired during failed startup. The CLI reports the startup cause alongside
  any missed join. The first termination trigger owns the hook chain through
  bootstrap cleanup or restart, and other triggers wait for that result.
  Compose allows 30 seconds for the aggregate shutdown waits and cleanup.

### Metrics

Product-focused signals only:

1. Upstream health/latency/auth
2. Shared-account capacity (active playbacks, reject rate)
3. Media transfers (distinct from playbacks)
4. Local userdata reliability
5. Auth/session anomalies
6. Runtime + SQLite pressure + telemetry drops

Active session = request activity within 5 minutes (memory last_seen).  
Active playback = progress within 90s TTL.

No schema changes for last_seen. Metric series are no longer memory-only:
ADR 0006 persists closed minutes, hourly rollups, playback sessions and problem
media streams, and charts read them from `/history/metrics`. Session liveness
(`last_seen`) stays in memory.

### Mutations

- Users: create; enable/disable; password reset. Username and synthetic_user_id
  immutable after create. Disable/password reset revoke all sessions transactionally.
- Sessions: revoke one or all for a user.
- Policies: CRUD + install-defaults + preview; pathpolicy validation; optional
  optimistic concurrency via `updated` (RFC3339) on update → 409 on mismatch.
  Since 0.13.0 policies and previews are served as snake_case controlplane
  DTOs, like route rules and endpoints.
- Gateway users share one backend identity. An enabled matching path-policy
  `deny` takes precedence over every matching `allow`, regardless of priority.
  Priority orders matches within the same action. Requests with no matching
  policy are allowed.
- Path patterns use a leading slash or the catch-all `*`. A terminal `*`
  matches a literal prefix. In patterns without a wildcard, `{name}` matches
  one path segment.
- Path policies, route rules and upstream endpoints: POST defaults `enabled` to
  true; PUT replaces the whole row and rejects a body without `enabled` (400
  `enabled_required`); all three accept the optional `updated` token (409
  `policy_conflict` / `rule_conflict` / `endpoint_conflict`).
- Upstream: reconfigure existing singleton only (no first-time create in admin).
  Requires fresh reauth ticket bound to admin session (password + MFA when
  enabled). Reauth accepts only tokens from password or OTP sign-in in the last
  two minutes and swaps the token into the current session (same session id,
  cookie and CSRF token). An empty backend password reuses the stored secret
  for the exact configured base URL after normalization. Retrying at an
  appended `/emby` base requires an explicit password.
  Admin checks the ticket and preflights media admission for non-forced
  requests. The shared operation prepares the stored configuration snapshot,
  probes the candidate against the pinned server, and takes the media gate.
  Admin consumes the ticket while holding the gate, just before the
  compare-and-swap transaction. Probe and admission failures leave the ticket
  usable. A conflict after consumption requires a fresh ticket. An exact
  no-op checks public server identity and spends the ticket on success.
  Active copies, audio jobs, or subtitle jobs return 409 for non-forced changes.
  Force closes admission and interrupts in-flight copies, then waits up to
  30 seconds for copy cleanup and ends the wait early on request cancellation.
  A successful swap advances the media generation, and stale selections abort
  before sending headers. The gate releases before logout. A failed change
  attempts logout only for an invocation-owned probe token. After a successful
  swap, logout failure for the replaced managed token surfaces as a cleanup
  warning. Logout gets a two-second grace period even after caller cancellation.
- Audit: mutation success is not rolled back solely because `audit_logs` write
  fails; failures are logged. Force reconfigure returns `audit_warning` in JSON
  when audit write fails after a successful mutation.
- Never return backend password/token. Never accept token/device_id/generation in body.

### Retention

- `GATEWAY_ADMIN_AUDIT_RETENTION_DAYS` default 30.
- The runtime schedules hourly session pruning and daily audit pruning.
  `pbstore` deletes expired or revoked sessions older than seven days and
  audit logs older than the configured retention.
- Audit browsing is bounded by time window, page size, and query deadline.

### Frontend

- Svelte + Vite static SPA, committed generated assets under `internal/adminui/dist`.
- Official PB login/MFA, immediate session exchange, no token persistence.
- Pages: Overview, Users, Activity, Traffic, System (policies + upstream).

## Consequences

- Public admin increases attack surface; always-on mount requires a valid trusted origin at startup.
- Opaque sessions reset on process restart (acceptable for ops UI).
- Unindexed audit queries remain bounded; historical deep search is out of scope for 0.7.
- Upstream reconfigure can disrupt active streams; force path is explicit and audited.
