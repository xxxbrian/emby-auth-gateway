# Emby Auth Gateway

Emby Auth Gateway is a PocketBase-backed reverse proxy for Emby clients. Gateway users sign in with gateway credentials while the process uses one configured singleton upstream, shared backend credential, and one active endpoint.

## Architecture

- `cmd/gateway` embeds PocketBase and registers Emby-compatible gateway routes under the fixed path `/emby`.
- PocketBase stores the canonical gateway schema in `pb_data`: users, upstream configuration, sessions, playback state, preferences, policies, and audit data.
- The gateway exposes Emby-compatible endpoints for clients and proxies authenticated requests to the real Emby server.
- The real Emby server remains private to the gateway network in the recommended deployment shape.

PocketBase superusers are administrators. They can use the PocketBase Admin UI and API to manage collections and operational data. Records in `users` are not administrators; they are ordinary Emby client users that can authenticate through the gateway only.

## Configuration

Gateway environment variables:

| Name | Required | Default | Notes |
| --- | --- | --- | --- |
| `GATEWAY_PUBLIC_URL` | No (recommended) | Request host/proxy headers for Emby URL rewrite when unset | Externally reachable gateway Emby base URL, including the fixed `/emby` path, for example `https://media.example.com/emby`. Without this URL, Emby URL rewriting may follow the inbound request host and produce unusable `127.0.0.1` URLs behind some proxies. Not required for admin mount. |
| `GATEWAY_ADMIN_AUDIT_RETENTION_DAYS` | No | `30` | Days to retain `audit_logs` rows for admin mutation history. |
| `GATEWAY_SERVER_ID` | No | `emby-auth-gateway` | Synthetic server id returned to clients instead of the backend Emby server id. |
| `GATEWAY_WEB_ASSETS_DIR` | No | unset (Web disabled) | Absolute or relative path to the Web assets root. Blank/unset disables Web: `/emby/web` returns 404 and never falls through to the authenticated API. |
| `GATEWAY_MEDIA_BUFFER_ENABLED` | No | `false` | Enables adaptive media buffering. Invalid boolean values fail startup. |
| `GATEWAY_MEDIA_BUFFER_BUDGET` | No | automatic when buffering is enabled | Optional hard budget as a positive integer immediately followed by `B`, `KiB`, `MiB`, or `GiB`; the parsed value is aligned down to 32 KiB and must remain at least 32 KiB. Leave unset for automatic memory-limit discovery. It is ignored while buffering is disabled; an explicitly empty value is invalid when enabled. |
| `GATEWAY_ADMIN_HISTORY_MINUTE_DAYS` | No | `30` | Days to retain per-minute history. |
| `GATEWAY_ADMIN_HISTORY_HOUR_DAYS` | No | `0` | Days to retain hourly history. |
| `GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS` | No | `0` | Days to retain playback history. |
| `GATEWAY_ADMIN_HISTORY_STREAM_DAYS` | No | `90` | Days to retain media stream history. |
| `GATEWAY_MIN_RESUME_PCT` | No | `5` | Percent of an item's runtime at which resume progress starts being offered. |
| `GATEWAY_MAX_RESUME_PCT` | No | `90` | Percent of an item's runtime beyond which progress counts as finished. |
| `GATEWAY_MIN_RESUME_DURATION_SECONDS` | No | `300` | Minimum item runtime in seconds for resume tracking. |

The four `GATEWAY_ADMIN_HISTORY_*_DAYS` settings accept whole numbers from
0 to 36500. Zero keeps those rows forever. Audit log retention requires a
positive number of days and defaults to 30 for invalid values.

Startup diagnostics identify the setting and the reason for each failure or
warning without printing the configured value.

When adaptive media buffering is enabled without an explicit budget, the gateway chooses one eighth of the tightest finite cgroup, `GOMEMLIMIT`, or physical-memory limit, capped at 2 GiB and aligned down to 32 KiB.

PocketBase runtime flags you will commonly use:

| Flag | Notes |
| --- | --- |
| `--http` | Listen address for `serve`, for example `0.0.0.0:8090` in containers. |
| `--dir` | PocketBase data directory. The default is `pb_data` under the working directory. |
| `--encryptionEnv` | Optional PocketBase app settings encryption environment variable. This is separate from gateway backend account storage. |

Backend client identity defaults stored with the singleton upstream:

| Field | Default |
| --- | --- |
| `backend_user_agent` | `SenPlayer/6.1.3` |
| `backend_authorization_client` | `SenPlayer` |
| `backend_authorization_device` | `Mac` |
| `backend_authorization_device_id` | Generated once by `setup` and saved as a UUID |
| `backend_authorization_version` | `6.1.3` |

Anonymous item-image origin always derives from the configured singleton upstream's active endpoint. The gateway probes only that endpoint tokenlessly, using its persisted client identity, and requires its live `ServerId` to match the singleton source. Only canonical `GET`/`HEAD /emby/Items/{id}/Images/{type}` routes, with an optional decimal image index, are anonymous. `/Users/.../Images/...`, media, metadata, and mutations remain authenticated. Explicit credentials or the resource cookie always use the authenticated path.

Fully validated anonymous images with a declared length below 128 KiB can be cached privately for 60 seconds. Streaming bodies, partial responses, HEAD responses, and errors use `Cache-Control: no-store`.

Anonymous image validation is best-effort at startup and during metadata refresh. A missing, malformed, mismatched, or temporarily unavailable singleton endpoint does not block authenticated service; anonymous item images return `503 no-store` until a successful validation publishes the active origin.

## Continue Watching

`GET /emby/Users/{userId}/Items/Resume` includes the next unwatched episode
of each started series by default, including when a client omits `IncludeNextUp`.
An unfinished episode takes priority for that series. The gateway sorts the
combined list by the user's viewing activity before applying `StartIndex` and
`Limit`. Clients with a separate `Shows/NextUp` row can send `IncludeNextUp=false`
to request only items with saved playback progress. The gateway checks recent
series first and skips individual shows whose episode lists are unavailable.
If the five-second recommendation budget runs out, the page and its total
cover saved progress only. A retry can reuse verified episode lists for up
to 30 seconds. The gateway reads the user's latest viewing state on each request.

## Optional audio conversion

The gateway can convert incompatible audio locally while copying the original
video. This is useful when a browser cannot decode EAC3/DTS and the upstream
does not provide conversion. Output is negotiated from the client's Emby device
profile, including channel limits: six-channel AAC is preserved when supported,
and stereo is selected when requested. Video encoding is not implemented.

Docker images include FFmpeg. Enable the feature in your deployment:

```sh
GATEWAY_AUDIO_TRANSCODING_ENABLED=true
GATEWAY_AUDIO_TRANSCODING_WORKERS=4
GATEWAY_AUDIO_CACHE_BUDGET=4GiB
```

Standalone binary deployments need `ffmpeg` on PATH, or an explicit
`GATEWAY_FFMPEG_PATH`. The gateway validates the runtime when conversion is
enabled and fails startup if required capabilities are unavailable. Invalid
conversion settings (the enablement flag, worker count, cache budget, or an
empty cache directory or FFmpeg path) also fail startup.

The initial input contract is finite, seekable MKV/MP4 with a valid video seek
index and client-compatible H.264/HEVC video. HLS output uses the negotiated
MPEG-TS or fragmented MP4 container. Compatible original playback remains direct. Audio/source selection,
pause/resume, and seek are handled through the existing Emby protocol.

`GATEWAY_AUDIO_CACHE_DIR` defaults to a dedicated directory under the system
temporary directory. It must be empty on first use or already gateway-owned;
never point it at PocketBase data or a general-purpose directory. Cache bytes
are reserved before writing, complete segments can be evicted and regenerated,
and pinned readers are protected. An exclusive directory lock prevents two
gateways from sharing mutable cache ownership. Restart clears this disposable
cache without changing playback history.

Worker slots default to 4 (configurable from 1 to 32), with a bounded lookahead
of four media segments. Registered playback plans can survive idle pauses for
up to six hours; an idle plan consumes no FFmpeg process. The cache defaults to
4 GiB and requires at least 16 MiB. The existing adaptive media buffer has its
own separate RAM budget.

`/admin` provides a Transcoding page with active/recent tasks, negotiated audio,
retained media intervals, resource use, and failure reasons. Generated-media
position does not update watched/resume state. Video conversion, tone mapping,
and subtitle burn-in remain outside this feature.

Run the complete native-player and Admin conversion regression with:

```sh
bash web/admin/scripts/run-audio-e2e.sh
```

It generates local media, builds a fresh gateway with temporary PocketBase data,
verifies a pinned original Emby Web package, and tests seeking, audio switching,
three independent users, continuous playback, and Admin layouts. An existing
prepared asset tree can be supplied with `EMBY_WEB_TEST_ASSETS`.

## Optional Web subtitles

This opt-in feature prepares deliverable subtitles for the gateway-hosted
`/emby/web/` player. It requires both a valid signed Web context cookie and an
authenticated `Emby Web` session. Native clients, unidentified clients, the
ordinary media proxy, and adaptive media buffering keep their existing paths.
Native-only use starts no subtitle probes or preparation jobs.

```sh
GATEWAY_WEB_SUBTITLES_ENABLED=true
GATEWAY_SUBTITLE_CACHE_BUDGET=128MiB
```

Valid upstream ASS, SRT, and WebVTT documents are validated and cached. A track
is prepared from its own upstream document; an empty or invalid delivery stays
hidden, and the gateway never reads the original media to rebuild it.
Only ready tracks appear in Web subtitle choices. Failed, unsupported, or pending
tracks are hidden; a missing default becomes subtitles Off
so subtitle failure alone does not reject otherwise playable audio/video.

The first visit may therefore show fewer subtitle choices. An explicit detail or
playback request can prepare the default/selected candidate within a small
budget. Later completion becomes visible when playback information is loaded
again; the original Web player's open menu does not receive a live update.
Refreshing `/emby/web/` also renews its context after a gateway restart.

The deployment uses one subtitle worker, independent of audio workers. A Web
response waits at most two seconds across its sources. Normal preparation has a
30-second deadline and every upstream document is capped at 8 MiB. These are
admission limits, not a promise that every track can be prepared. Local container
extraction, whole-file scanning, MP4 subtitle indexing, embedded ASS recovery,
PGS/VobSub conversion, OCR, and subtitle burn-in are not implemented. A 50 GB
file is never downloaded in full by this feature just to find a subtitle.

`GATEWAY_SUBTITLE_CACHE_DIR` defaults to
`<system temp>/emby-gateway-subtitles` for a standalone binary. Compose instead
uses the separate `gateway_subtitle_cache` volume at `/app/subtitle_cache`.
Changing that path in Compose requires a matching volume mount. Each budget
accepts an integer with `B`, `KiB`, `MiB`, or `GiB`, from 1 MiB through 16 GiB.
Keep the directory separate from PocketBase and the audio cache.

The cache owns one marked, locked subdirectory. Prepared documents are scoped to
the current process and cleared at startup; the 4096-entry limit bounds files and
metadata as well as bytes. There is no raw source cache, and increasing this
budget does not enable whole-file scanning. The 128 MiB default is separate from
the audio disk cache and media-buffer RAM budget.

Invalid subtitle settings, cache startup failure, or unavailable local Web assets
disable this optional runtime without stopping the existing audio/video service.
If Web context verification is available, unavailable subtitle tracks stay
hidden in confirmed Web responses. `/admin` → **Web subtitles** shows the status
and reason, source sizes, the cache budget, active grants, and each track's
availability and output format. Admin reads never start work.
Turning `GATEWAY_WEB_SUBTITLES_ENABLED=false` restores the original Web subtitle
metadata path; no database migration or vendor JavaScript change is involved.

Run the isolated browser closure with:

```sh
bash web/admin/scripts/run-subtitle-e2e.sh
```

The runner uses generated media, temporary PocketBase data, and pinned,
unmodified Emby Web assets. It exercises native-client isolation alongside Web
subtitle rendering of both embedded languages including later cues, seeking,
language switching, and Admin visibility. `EMBY_WEB_TEST_ASSETS` can reuse an
existing asset tree. Unit tests extract both languages from the committed
Matroska fixture; they are not full-movie performance measurements. See [ADR 0005](docs/adr/0005-web-subtitles.md) and the
[design and evidence notes](docs/design/shared-source-cache-and-subtitles.md)
for the implementation boundary and deferred extensions.

## Local Compose

Copy `.env.example` to your own local `.env`. The base compose file starts only the gateway; add `docker-compose.dev.yml` when you want the local Emby container.

```sh
docker compose -f docker-compose.yml -f docker-compose.dev.yml up --build
```

Open Emby at `http://localhost:8096` and complete its first-run setup. Create the real backend Emby user that the gateway should control, then configure the gateway records with the setup command below.

## Administrator Setup

Build the gateway first when running outside Compose:

```sh
go build -o ./bin/gateway ./cmd/gateway
```

Create a PocketBase superuser for the gateway instance:

```sh
./bin/gateway superuser create admin@example.com 'replace-with-a-strong-password'
```

For Docker Compose:

```sh
docker compose run --rm gateway superuser create admin@example.com 'replace-with-a-strong-password'
```

The PocketBase Admin UI is available at `http://localhost:8090/_/` when the gateway is running (keep `/_/` and `/api` on a private management origin in production).

### Admin control plane (always on)

The gateway always mounts a public superuser admin SPA and JSON API under `/admin` and `/admin/api/v1`. There is no feature flag to disable it.

Admin writes require the browser `Origin` to match the request origin. When `Origin` is absent, the request must send `Sec-Fetch-Site: same-origin`. The same scheme determines whether admin session cookies use `Secure`.

Sign in with a PocketBase superuser (including MFA when enabled). The SPA exchanges the superuser JWT for an opaque admin session cookie and never stores the JWT in browser storage.

Local example:

```sh
# GATEWAY_PUBLIC_URL optional but recommended for Emby URL rewrite
GATEWAY_PUBLIC_URL="http://localhost:8090/emby" \
./bin/gateway serve --http=127.0.0.1:8090
# Admin UI: http://localhost:8090/admin/
```

## Gateway Setup

For a fresh installation, create the singleton upstream, then create gateway users. The identity flags are optional and default to the values above.

```sh
./bin/gateway setup upstream create \
  --emby-url http://localhost:8096/emby \
  --backend-username real-emby-user \
  --backend-password-file /run/secrets/emby_password

./bin/gateway setup user \
  --gateway-username alice \
  --gateway-password-stdin < /run/secrets/alice_password
```

Choose one password source per command. Use `--backend-password-file` or `--backend-password-stdin` for the upstream account and `--gateway-password-file` or `--gateway-password-stdin` for a gateway user. Supply one nonempty line of up to 64 KiB. The command reads through EOF and removes one trailing LF or CRLF, preserving spaces.

Existing scripts can still use `--backend-password` and `--gateway-password`. Values passed directly on the command line can appear in shell history and process listings.

The gateway generates a 32-character lowercase hexadecimal Emby user ID for each new user. Use `--synthetic-user-id` to supply an ID in that format. When updating a user, omit the flag to keep the stored ID.

Use `--backend-user-agent`, `--backend-authorization-client`, `--backend-authorization-device`, and `--backend-authorization-version` on `setup upstream create` only when the backend requires a different client identity. The setup command generates and persists the upstream device ID.

### Database contract and upgrades

A fresh database initializes the canonical schema. After PocketBase finishes its own system bootstrap, gateway schema validation is read-only: it accepts the exact current schema and refuses partial, modified, or older schemas without writing or taking a backup.

- For an existing database from v0.12.6 through v0.13.2, stop the old gateway and start **v0.13.3 once** with the same data directory before starting v0.13.4. v0.13.3 validates the previous schema, saves `pre-0-13-3-schema-*.zip` to the configured PocketBase backup destination (by default `pb_data/backups`), and applies the schema change in one transaction. Confirm startup succeeds before moving on. v0.13.4 has no upgrade step: it refuses those databases until v0.13.3 has upgraded them.
- For a database from v0.12.5 or earlier, start v0.12.6 once first. Then follow the v0.13.3 upgrade above.
- To roll back, stop the gateway, extract the pre-upgrade backup into an empty data directory, and start the previous binary with `--dir` pointing to that directory.

## Start Commands

Run directly:

```sh
GATEWAY_PUBLIC_URL="http://localhost:8090/emby" \
./bin/gateway serve --http=127.0.0.1:8090
```

Run with Compose:

```sh
docker compose up --build gateway
```

Run with the local Emby development container:

```sh
docker compose -f docker-compose.yml -f docker-compose.dev.yml up --build gateway emby
```

## Emby Web (optional)

Emby Web is an optional, read-only static surface at fixed paths `/emby/web` and
`/emby/web/...`. It is independent of the authenticated reverse proxy: Web routes
never fall through to API auth, and `serve` never downloads or installs assets.

### Enablement

| Condition | Behavior |
| --- | --- |
| `GATEWAY_WEB_ASSETS_DIR` unset/blank | Web disabled: `/emby/web` returns **404**. |
| Assets dir set, missing or incomplete canaries | **503** on Web paths. |
| Assets dir set, canaries present | Ready: serves files from disk; `/emby/web` → **308** `/emby/web/`; host-root `/` → **308** `/emby/web/`. |

Gateway trusts the directory you point at. There is no catalog, installer CLI, or
per-file hash verification at runtime.

### Asset layout

`GATEWAY_WEB_ASSETS_DIR` is the web root itself:

```text
web-root/
  index.html
  manifest.json
  strings/en-US.json
  modules/...
  ...
```

Required canaries: `index.html`, `manifest.json`, `strings/en-US.json`.

### Publishing static packages

Static assets are produced by a separate workflow (not the Gateway binary release):

1. Actions → **Publish Emby Web Static**
2. Input `emby_version` = Emby Server / mbServer version (for example `4.9.5.0`)
3. Input `emby_image_digest` = **required** pin: full RepoDigest (`emby/embyserver@sha256:…`), bare `sha256:…`, or image ID of the `emby/embyserver` image to extract
4. Workflow pulls `emby/embyserver:<version>`, verifies the resolved image matches the pin (fail closed), extracts `/system/dashboard-ui`, packs a tarball
5. Creates a GitHub Release named `emby-web-static-<version>-YYYYMMDD` (no `latest` label)
6. Same name already exists → workflow fails (no overwrite)

Local equivalent:

```sh
tools/emby-web-static/extract.sh \
  --version 4.9.5.0 \
  --out /tmp/web-root \
  --expect-digest 'emby/embyserver@sha256:…'
tools/emby-web-static/pack.sh --version 4.9.5.0 --src /tmp/web-root --out /tmp/dist
```

(`EMBY_WEB_EXPECT_DIGEST` may be used instead of `--expect-digest`.)

### Deploy with Compose

Before pointing the gateway at a release package:

1. Verify `SHA256SUMS` against the downloaded tarball.
2. Unpack into a **fresh** directory; inspect `SOURCE_DIGEST` and confirm it matches the image pin you expect.
3. Mount that directory **read-only** into the gateway; restart after the mount is in place.

```sh
# After verify + unpack onto the host:
GATEWAY_WEB_ASSETS_HOST=/absolute/path/to/web-root docker compose -f docker-compose.yml -f docker-compose.web.yml up --build -d
```

Base `docker compose up` without the overlay remains API-only.

### Local binary

```sh
export GATEWAY_WEB_ASSETS_DIR=/path/to/web-root
export GATEWAY_PUBLIC_URL=http://localhost:8090/emby
./bin/gateway serve --http=127.0.0.1:8090
```

### Browser canaries and CORS

`app.emby.media` manual server checks anonymously fetch:

- `/emby/web/manifest.json`
- `/emby/web/index.html` (also served as `/emby/web/`)
- `/emby/web/strings/en-US.json`

Only those canaries grant CORS, and only to origin `https://app.emby.media`
(simple GET/HEAD: `Access-Control-Allow-Origin` + `Vary: Origin`; OPTIONS
preflight: `204`, methods `GET, HEAD`, no credentials). Ordinary Web assets do
not grant CORS.

Two JS modules receive serve-time host injection (`mb3admin.com` → request host);
on-disk files are never modified.

### Public reverse proxy

Expose the Emby surface (`/emby`, including `/emby/web` when enabled) to clients
on the **public Emby Web origin**.

PocketBase admin must live on a **separate private management origin or network**
(not merely a path block on the same host). Hosting `/_/` and `/api` on the same
origin as Emby Web is unsafe even if a reverse proxy “blocks” those paths:
same-origin browser JS from the Web surface can still target them if they are
reachable under that origin. Put PocketBase Admin UI and collection APIs on a
private management hostname/VPN only.

Redact sensitive query tokens (`api_key`, `access_token`, `token`, `X-Emby-Token`)
from access logs case-insensitively.

## Releases

Release Docker images are published to GitHub Container Registry:

```sh
docker pull ghcr.io/xxxbrian/emby-auth-gateway:0.8.0
docker pull ghcr.io/xxxbrian/emby-auth-gateway:latest
```

Images are built for `linux/amd64` and `linux/arm64`. GitHub Releases also include Linux and macOS binary archives plus `checksums.txt`.

The gateway is unix-only: it uses `golang.org/x/sys/unix` for file locking, no-follow opens and process control, and Windows builds are not supported. Every file that imports it is constrained with `//go:build unix` (or a `_linux`/`_darwin` file suffix), and there are no non-unix stubs.

Publishing a GitHub Release automatically builds the Docker image and release binaries. The release workflow can also be run manually for an existing tag, with an option to control whether the image is tagged as `latest`.

## Verification

Anonymous public server info should be available through the gateway under fixed `/emby`:

```sh
curl -i "http://localhost:8090/emby/System/Info/Public"
```

PocketBase gateway collections should not be anonymously readable:

```sh
curl -i http://localhost:8090/api/collections/users/records
curl -i http://localhost:8090/api/collections/gateway_sessions/records
curl -i http://localhost:8090/api/collections/audit_logs/records
curl -i http://localhost:8090/api/collections/playback_sessions/records
curl -i http://localhost:8090/api/collections/user_item_data/records
curl -i http://localhost:8090/api/collections/item_child_counts/records
curl -i http://localhost:8090/api/collections/display_preferences/records
curl -i http://localhost:8090/api/collections/path_policies/records
curl -i http://localhost:8090/api/collections/upstream_sources/records
curl -i http://localhost:8090/api/collections/upstream_endpoints/records
```

Login through the gateway and use the returned gateway token:

```sh
TOKEN="$(curl -sS "http://localhost:8090/emby/Users/AuthenticateByName" \
  -H 'Content-Type: application/json' \
  -H 'X-Emby-Authorization: Emby Client="curl", Device="shell", DeviceId="smoke", Version="1"' \
  --data '{"Username":"alice","Pw":"gateway-client-password"}' \
  | jq -r '.AccessToken')"

curl -i "http://localhost:8090/emby/System/Info" -H "X-Emby-Token: $TOKEN"
curl -i -X POST "http://localhost:8090/emby/Sessions/Logout" -H "X-Emby-Token: $TOKEN"
curl -i "http://localhost:8090/emby/System/Info" -H "X-Emby-Token: $TOKEN"
```

The final request should return `401` after logout.

The scripted smoke test covers the same baseline:

```sh
USERNAME=alice PASSWORD='gateway-client-password' ./scripts/smoke.sh
```

Useful smoke variables:

- `GATEWAY_URL` defaults to `http://127.0.0.1:8090`.
- `PB_URL` defaults to `GATEWAY_URL`.
- Emby-compatible routes are always under fixed `/emby`.
- `USERNAME` / `PASSWORD` (or `SMOKE_USERNAME` / `SMOKE_PASSWORD`) are required gateway credentials unless `SMOKE_WEB_ONLY=1`.
- `SMOKE_OPTIONAL_MEDIA=1` enables optional Items verification and requires `SYNTHETIC_USER_ID`.
- `SMOKE_M3U8_PATH` optionally verifies an m3u8 path when optional media checks are enabled.
- `CURL_OPTS` optional extra curl flags (word-split), for example `-k`.
- `SMOKE_WEB=disabled` checks canonical disabled Web behavior (`/emby/web/` → 404). Use when Web is not enabled.
- `SMOKE_WEB=ready` checks the three canaries and exact CORS for `https://app.emby.media` against an already-ready Web install (synthetic fixtures are fine; official bytes are not required). Default smoke leaves `SMOKE_WEB` unset and stays hermetic.
- `SMOKE_WEB_ONLY=1` (**test-only**): requires `SMOKE_WEB=disabled|ready`, skips credentials and API/login checks, runs only Web checks. Used by the hermetic Go deployment smoke (`TestSyntheticReadyDeploymentSmoke`).
- `SMOKE_WEB_NON_CANARY_PATH` (**test-only**, ready mode): relative path under `/emby/web/` that must return 2xx **without** CORS grant (proves canary-only CORS).

Examples:

```sh
# Default API smoke (no Web checks)
USERNAME=alice PASSWORD='gateway-client-password' ./scripts/smoke.sh

# Expect Web disabled (404 on /emby/web/)
SMOKE_WEB=disabled USERNAME=alice PASSWORD='gateway-client-password' ./scripts/smoke.sh

# Expect ready Web canaries + CORS (gateway already serving a web root)
SMOKE_WEB=ready USERNAME=alice PASSWORD='gateway-client-password' ./scripts/smoke.sh

# Test-only Web surface (no credentials; CI fixture server)
SMOKE_WEB=ready SMOKE_WEB_ONLY=1 GATEWAY_URL=http://127.0.0.1:PORT ./scripts/smoke.sh
```

CI runs `TestSyntheticReadyDeploymentSmoke` (fixture web root + local HTTP
server + `SMOKE_WEB_ONLY=1`) before the full Go suite. That path never downloads
or embeds official Emby Web bytes.

**Deferred:** Firefox BiDi / real browser UI login-home-logout against official
assets remains a manual end-to-end gate when a matching web root is available.
Hermetic HTTP canary/CORS smoke is the automated stand-in in CI.

## Security Notes

- Keep the canonical PocketBase collections locked down. `users`, `gateway_sessions`, `audit_logs`, `playback_sessions`, `user_item_data`, `item_child_counts`, `display_preferences`, `path_policies`, `upstream_sources`, and `upstream_endpoints` should not be anonymously readable or writable. PocketBase superusers bypass collection rules and are the intended administrators.
- Gateway users are client identities only. Ordinary `users` records cannot access the PocketBase API and must not be used as an administrator boundary.
- Gateway tokens are stored only as SHA-256 hashes.
- WebSocket connections close when their gateway session expires, is revoked, or is deleted. Logging out on one device closes all connections using that token. Disabling a user or resetting their password revokes all of that user's sessions.
- WebSocket clients receive library changes, remote playback commands (`Play`, `Playstate`, `GeneralCommand`), keepalives, server restart and shutdown notices, and package installation results. The gateway filters shared-account activity, session lists, personal updates, offline sync notifications, `PackageInstalling` progress and unknown events, including custom plugin messages. Client subscriptions still reach Emby, which may continue producing updates that the gateway discards.
- The gateway negotiates WebSockets without compression. It processes upstream text messages up to 1 MiB across all fragments and skips larger updates through 16 MiB so later notifications can still arrive. Messages over 16 MiB, binary messages and invalid framing end the connection.
- Backend Emby passwords and backend Emby session tokens are stored as plaintext fields in PocketBase so administrators can configure and inspect backend records in the Admin UI. PocketBase superuser access or direct database file access is secret access.
- Do not expose the real Emby backend directly to untrusted clients when testing gateway isolation.
- On the public reverse proxy, expose `/emby` (and `/emby/web` when enabled). Keep PocketBase `/_/` and `/api` on a private management origin/network — path blocks on the public Emby Web origin alone are insufficient against same-origin JS.
- Client IPs (gateway login lockout keys, `audit_logs.remote_ip`, admin rate limits) come from PocketBase's `trustedProxy` settings (Dashboard > Settings > Application, or `trustedProxy` in the settings API). With no trusted headers, the gateway uses the TCP peer address and ignores `X-Forwarded-For`. Behind a proxy, list the header your proxy sets, for example `CF-Connecting-IP` behind Cloudflare. Changes apply to the next request.
- A configured `trustedProxy` header list also enables `X-Forwarded-Host` and `X-Forwarded-Proto` for request origins. Have the proxy closest to the gateway set those headers or append its value last, and restrict gateway access to your trusted proxy. `GATEWAY_PUBLIC_URL` takes precedence for Emby URL rewriting.
- PocketBase activity logs omit successful responses and redirects from the mounted `/emby` API and `/emby/web` routes. HTTP 4xx and 5xx responses remain logged with tokens redacted from request URLs and referrers.
- Do not commit `.env` files or real secrets. `.env.example` contains placeholders only.

## Troubleshooting

- Login returns `401`: verify the gateway username/password created with `setup user` and that the `users` record is enabled.
- Login returns `502 backend authentication failed`: verify the singleton active endpoint, its shared backend credentials, and network reachability. In Compose, the endpoint URL is commonly `http://emby:8096/emby`.
- Proxied requests return `401`: the gateway token may be missing, expired, revoked, or sent under an unsupported header/query name. Supported inputs include `X-Emby-Token`, `X-MediaBrowser-Token`, Emby authorization headers, `api_key`, `access_token`, and `token`.
- URLs in Emby responses point at the backend: set `GATEWAY_PUBLIC_URL` to the public gateway base URL including `/emby`.
- The smoke script fails on PB side-door checks with `2xx`: lock down the PocketBase collection API rules before treating the deployment as safe.
- `/emby/web/` returns 404: Web is disabled (`GATEWAY_WEB_ASSETS_DIR` unset/blank). Expected for API-only deployments.
- `/emby/web/` returns 503: assets dir is set but missing, not a directory, or missing canaries (`index.html`, `manifest.json`, `strings/en-US.json`).
