# ADR 0005: Optional Web subtitle preparation

## Status

Implemented 2026-09-12; narrowed 2026-12-06. Local container recovery and its
playback source capture are removed. Existing playback isolation takes precedence
over recovering every subtitle.

## Context

Some upstream embedded SubRip delivery endpoints return an empty document even
though the original MKV contains subtitle packets. Native clients can use the
original tracks. Web playback instead requests separately delivered text.
Scanning a high-bitrate movie to repair that endpoint can transfer tens of
gigabytes, contend with playback, and repeat work when languages change.

The approved design calls for shared source ranges and separate subtitle
artifacts. Recovery covers upstream subtitle documents; the earlier indexed
Matroska path is gone. It can hide an unavailable Web track rather than introduce
unbounded work or destabilize established playback.

## Decisions

### Entry and isolation

- `GATEWAY_WEB_SUBTITLES_ENABLED` defaults to `false`. With it disabled, existing
  metadata, media readers, audio negotiation, and client behavior continue along
  their original paths.
- Only successful canonical local Web document requests establish a signed,
  host-bound `EmbyGatewayWebContext` cookie. It is separate from gateway login,
  scoped to `/emby`, HttpOnly and SameSite=Strict, and Secure outside loopback
  development. It expires after 24 hours; the signing key changes on restart.
- Admission additionally requires an authenticated session declaring `Emby Web`
  and no contradictory client/device/origin/fetch evidence. Browser-looking
  User-Agent, DeviceProfile, a VTT request, or cached content alone cannot opt in.
- Native and unidentified clients retain original subtitle metadata and never
  start probes or preparation. Their media readers are not wrapped.
- Web filtering happens on the response projection, not shared catalog records.
  Playback progress, completion, and personal state remain gateway-local and
  independent of subtitle production.
- Startup failure in this optional module is reported in Admin and does not
  prevent the existing service from starting. If Web context can be verified,
  the Web projection hides tracks the unavailable runtime cannot deliver.

### Preparation and Web projection

`internal/subtitles` owns jobs, per-Web-viewer lifetimes, artifact grants, and
cache budgets. The gateway supplies an authenticated subtitle-document reader
using its existing credential, redirect, route-policy, and media-source checks.

Only a PlaybackInfo negotiation admits preparation, and it bounds the sources it
probes. Every other response, including library listings and an authenticated
item detail, projects existing ready artifacts without starting or widening work.
Healthy ASS, SRT, or WebVTT is validated and saved as a complete document. A
nonempty invalid document does not become available.

Each supported track is prepared from its own upstream document; an empty or
invalid delivery stays hidden behind a preview budget.

Only ready, currently authorized artifacts appear in Web `MediaStreams` and
subtitle-presence indicators. Track indexes are preserved, and the projected
`Language` is the upstream metadata with string aliases normalized to one BCP 47
tag and script or region retained; absent or non-string metadata is passed
through unchanged because identity is the stream index, not the language.
Missing defaults or
requests resolve to subtitles Off so subtitle failure does not independently
reject audio/video negotiation. Availability can reappear on later metadata
refresh. The vendor Web code is unchanged: there is no promise of a live update
to an already-open subtitle menu or of immediate subtitles on a first visit.

SRT conversion lowercases the shared `i`, `b` and `u` emphasis tags and removes
`font` wrappers while keeping their text. It decodes character references once,
then escapes literal text so encoded tags and unknown markup stay visible.
Lines emptied by removing font tags are skipped to keep the rest of the cue
together. A recognizable timing line ends the payload even when the source
omits the blank separator. Timestamps use WebVTT decimals and retain trailing
cue settings. WebVTT and ASS/SSA documents pass through unchanged.

HTTP delivery authenticates both the gateway session and a bounded opaque grant
scoped to its owner, playback, item, source, and track. Even a cached upstream
document rechecks the original delivery path policy and current upstream binding
without a new origin request. Route the subtitle document and PlaybackInfo to
the same Emby endpoint. A broad `GET /Videos/*` rule can also match subtitle
documents. If it selects another endpoint, preparation skips the request and
Admin reports `route_mismatch`. Saved documents also validate source identity
before reuse. Actual playback takes over earlier preview
admissions for the same viewer, item, and source, so stopping it also releases
their work and grants. Selecting Off cancels obsolete preview preparation unless
another Web viewer still needs it. A viewer leaving releases only its work;
a native viewer never keeps Web preparation alive. Lease expiry handles abandoned
tabs whose final playback report did not arrive.

### Cache ownership and limits

The runtime keeps one bounded document store, `eag-subtitle-artifacts-v1`
(128 MiB, 4096 entries) under `GATEWAY_SUBTITLE_CACHE_DIR`, with ownership
markers and an exclusive lock. Compose mounts `/app/subtitle_cache`. Audio writes
to marked `segments-v2`. The retired `GATEWAY_AUDIO_CACHE_DIR/segments` child is
cleaned on the first start after an upgrade: its staging files
`part-<digits>` and committed segments `part-<digits>.m4s` are removed, then
the empty directory. Any other entry is left untouched and outside the cache,
and needs manual cleanup. No source range cache or capture writer exists.

Keys represent source identity, not URLs or tokens; rotation changes no bytes.

Production composition uses these fixed bounds:

| Limit | Value |
| --- | ---: |
| Subtitle workers | 1, separate from audio workers |
| Per-source synchronous preparation wait | 1.5 seconds |
| Total Web response preparation wait | 2 seconds across sources |
| Normal job deadline | 30 seconds |
| Upstream subtitle document | 8 MiB maximum |
| Subtitle artifact | 8 MiB maximum |
| Sources / tracks per source | 64 / 64 |
| Subtitle grants | 2048 |

The timeout and size limits are hard admission limits, not performance
guarantees. Existing audio disk and adaptive-buffer RAM budgets remain separate;
there is no new global scheduler or retroactive change to their reservations.

### Observation and packaging

Composition occurs in `cmd/gateway`. Telemetry exposes only an in-memory snapshot
through a provider; observations cannot schedule source access or preparation.
The superuser-only `GET /admin/api/v1/subtitles` uses bounded pagination and a
100 KiB response limit. Admin shows enablement/failure reason, source size,
workers, managed cache bytes, grants, per-track output bytes/cues, whether a
source is queued or preparing, and the pending/ready track totals derived from
the cached artifacts themselves. It describes local preparation, not any one
request's delivery authority. It does not expose source URLs,
credentials, subtitle text, or cache keys as capabilities.

The service still ships as one Go process and the existing Docker image. The
subtitle reader adds no new executable, daemon, database schema, CGO requirement,
or FFmpeg dependency beyond the runtime already included for audio conversion.

## Explicitly deferred

- Full-file or resumable background scans, operator prewarming, and a shared
  multi-language scan job. There is no setting that enables scanning now.
- MP4 subtitle indexing, embedded ASS recovery, PGS/VobSub conversion, OCR, and
  video/subtitle burn-in.
- Incremental subtitle windows, partial coverage persistence, live Web-menu
  updates, and a universal low-latency guarantee for all media.
- Wrapping the ordinary proxy or native media streams, general source-I/O
  priority scheduling, merging adjacent cache ranges, and a single disk budget
  governing all existing caches.

These may be evaluated independently later. A missing document or exhausted
budget yields a hidden Web choice rather than a sequential source scan.

## Verification and practical limits

Package tests cover document validation, multi-viewer ownership/cancellation,
cache bounds/eviction, upstream failure classification, and native/off isolation.
Both committed Matroska languages are extracted through the document path, and a
playback regression asserts that Web audio conversion no longer captures chunks.

`bash web/admin/scripts/run-subtitle-e2e.sh` builds fresh temporary services and
uses a pinned unmodified Emby Web package. The browser closure covers rendered
Chinese and English cues including later cues, seeking, language changes, native
requests before/after Web preparation, and Admin. `SUBTITLE_E2E_MODE=rapid` selects the separate rapid-seek closure;
`SUBTITLE_E2E_FEATURE_ENABLED=false` permits the same flow with this feature off.
That manual 24-seek comparison reproduced a latched original-player playback
error with recovery disabled, despite media later becoming ready; the enabled
run was clean on the same binary and media. The rapid diagnostic is not a
regular CI gate and is not evidence that every existing seek race is fixed.
Runtime/codec tests, the existing audio closure, and the original Admin closure
remain separate regression gates. A fixture result must not be presented as
production throughput or universal browser coverage.

See [the design evidence and future direction](../design/shared-source-cache-and-subtitles.md),
[ADR 0001](0001-admin-control-plane.md), and [ADR 0004](0004-on-demand-audio-transcoding.md).
