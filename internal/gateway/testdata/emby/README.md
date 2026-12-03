# Sanitized Emby JSON fixtures

Small offline responses captured from local `emby/embyserver:4.9.5.0` containers
with ephemeral config, synthetic users, and FFmpeg-generated 10-second MP4 files.
The library contains two movies with NFO metadata and a series with three episodes
across two seasons. Episodes, Latest, Recommendations, and Sessions were captured
over the container's loopback interface with Docker networking disabled.

## Sanitization rules

- Remove all access tokens, passwords, private URLs, remote endpoints, and filesystem paths.
- Replace server, preference, user, device, session, and media source IDs with
  stable synthetic values. Match item IDs across captures to `items_query.json`.
- Trim incidental session timestamps, device metadata, and playback media details.
  Preserve the field names, nesting, and types of retained values.

## Fixtures

- `items_query.json` captures `GET /emby/Users/{userId}/Items?Recursive=true&IncludeItemTypes=Movie,Series,Season,Episode&Fields=ProviderIds,RecursiveItemCount,ChildCount,ParentId`.
  Movie `"9"` carries conflicting backend `UserData`. The series has `ChildCount=2`
  and `RecursiveItemCount=3`.
- `display_preferences.json` captures `GET /emby/DisplayPreferences/usersettings?userId={userId}&client=emby`
  after saving `CustomPrefs`.
- `shows_episodes.json` captures `GET /emby/Shows/{seriesId}/Episodes?UserId={userId}&Fields=ProviderIds,ParentId`.
  The response contains each episode's series, season, and sort indices.
- `items_latest.json` captures `GET /emby/Users/{userId}/Items/Latest?Fields=RecursiveItemCount,ChildCount&GroupItems=true`
  before marking any titles played. The array contains both movies and the grouped series.
- `movies_recommendations.json` captures `GET /emby/Movies/Recommendations?UserId={userId}`
  after the viewer marked Synthetic Movie played. Both movie NFOs name the same synthetic
  director, yielding a `HasDirectorFromRecentlyPlayed` group with nested `Items`.
- `sessions.json` captures `GET /emby/Sessions` as the synthetic admin after the viewer
  sent `POST /emby/Sessions/Playing` for Synthetic Movie. The playing session uses
  `device-backend` and carries `NowPlayingItem`. The admin session uses `device-idle`.
