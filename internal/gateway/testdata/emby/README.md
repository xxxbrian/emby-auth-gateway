# Sanitized Emby JSON fixtures

Small offline response fixtures captured from an isolated local `emby/embyserver:4.9.5.0`
container initialized with ephemeral config, a synthetic admin user, and FFmpeg-generated
10-second synthetic MP4 files (two movies with minimal NFO tags and one two-season,
three-episode series).

## Sanitization rules

- Remove all access tokens, passwords, private URLs, remote endpoints, and filesystem paths.
- Replace random container identifiers (`ServerId`, `DisplayPreferences.Id`, session/user IDs)
  with deterministic synthetic values (`server-capture`, `usersettings`).
- Keep Emby's wire field names, nesting, and numeric/boolean types verbatim so offline tests
  exercise real Emby response shapes without requiring Docker in CI.

## Fixtures

- `items_query.json`: `GET /emby/Users/{userId}/Items?Recursive=true&IncludeItemTypes=Movie,Series,Season,Episode&Fields=ProviderIds,RecursiveItemCount,ChildCount,ParentId`
  (two movies with conflicting backend `UserData` on `"9"`, one series with `ChildCount=2`
  and `RecursiveItemCount=3`, two seasons, and three episodes).
- `display_preferences.json`: `GET /emby/DisplayPreferences/usersettings?userId={userId}&client=emby`
  after saving `CustomPrefs`.
