# YouTube Media Downloader

[![Tests](https://github.com/FizzyGalacticus/ytdm/actions/workflows/test-and-publish.yml/badge.svg)](https://github.com/FizzyGalacticus/ytdm/actions/workflows/test-and-publish.yml)
[![Coverage](https://codecov.io/gh/FizzyGalacticus/ytdm/branch/master/graph/badge.svg)](https://codecov.io/gh/FizzyGalacticus/ytdm)

Automated YouTube and Patreon video downloader with channel monitoring, retention management, and a web interface.

## Features

- Monitor YouTube channels and Patreon creators, and automatically download new videos
- Download individual YouTube videos and Patreon posts
- Give a channel both a YouTube and a Patreon link to keep its videos together, without storing the same video twice
- Per-channel and per-video retention policies with cutoff dates
- Web UI for configuration and management
- Channels list sorted alphabetically with expandable downloaded-video panels
- Download status indicator for individually tracked videos
- Color-coded scoped logs with channel/video filtering
- REST API for programmatic control
- Cookie support for bypassing YouTube's rate limits and downloading the Patreon posts your membership includes, with a Firefox/Chrome extension that keeps them synced automatically
- Automatic yt-dlp updates
- Docker support with multi-stage builds
- Concurrent downloads with configurable limits
- SQLite (default) or PostgreSQL storage, with a command to move data between them
- Webhook notifications (ntfy or generic JSON) for new videos, pending videos, failures, and expiring cookies
- Subtitle files saved next to each download (uploaded subtitles, or YouTube's automatic captions as a fallback)
- [SponsorBlock](https://sponsor.ajay.app/) segments (sponsor reads, intros, self-promotion and so on) added to every YouTube download as `[SponsorBlock]: ...` chapters. Nothing is cut from the video, and if the SponsorBlock API is unreachable the video is downloaded without them
- Live download queue with per-download progress in the web UI
- `/health` endpoint for container health checks

## Quick Start

### Docker (Recommended)

```bash
# Using docker-compose
docker-compose up -d

# Or manually
docker build -t ytdm .
docker run -d -p 8080:8080 \
  -v $(pwd)/data:/app/data \
  -v $(pwd)/downloads:/app/downloads \
  ytdm
```

Access the web UI at `http://localhost:8080`

### Local

**Requirements:** Go 1.21+, Python 3, yt-dlp, Deno or Node.js, ffmpeg (optional)

yt-dlp needs a JavaScript runtime for YouTube. It uses Deno when that's installed; otherwise ytdm tells it to use Node.js. The Docker image includes Deno.

Outside Docker, `data/` and `downloads/` are kept next to the `ytdm` binary, wherever you start it from. If the directory you start it in already has ytdm's `data/`, that one is used. To keep downloads somewhere else, set `download_dir` in the config. In Docker the paths are `/app/data` and `/app/downloads`.

```bash
# Quick start script
./run-local.sh

# Or manually
go build -o ytdm
./ytdm
```

## Configuration

All configuration can be managed through the web UI or by editing `data/config.json`:

```json
{
  "check_interval_seconds": "5m0s",
  "retention_days": 7,
  "disable_pruning": false,
  "download_dir": "downloads",
  "file_name_pattern": "%(title)s-%(id)s.%(ext)s",
  "max_concurrent_downloads": 3,
  "yt_dlp": {
    "path": "yt-dlp",
    "update_interval_seconds": "24h0m0s",
    "cookies_browser": "firefox",
    "cookies_file": "data/cookies.txt",
    "patreon_cookies_file": "data/cookies-patreon.txt",
    "extractor_sleep_interval_seconds": "0s",
    "download_throughput_limit": "",
    "restrict_filenames": false,
    "cache_dir": "data/yt-dlp-cache"
  }
}
```

### Key Settings

**Note:** Duration fields in `data/config.json` use Go duration strings (e.g. `"5m0s"`, `"24h0m0s"`). The web UI still accepts seconds and converts internally.

- **check_interval_seconds**: How often to check for new videos (default: `5m0s`)
- **retention_days**: Default retention period in days (default: 7)
- **disable_pruning**: Disable all automatic pruning globally (default: false)
- **max_concurrent_downloads**: Number of simultaneous downloads (default: 3)
- **media_server_download_dir**: The download directory as your media server sees it, when it mounts the folder somewhere else (for example ytdm's `/app/downloads` is Jellyfin's `/youtube`). Jellyfin only accepts absolute image paths in `.nfo` files, so ytdm writes each thumbnail's path under this directory. Leave empty when both see the same path. Existing `.nfo` files are updated at startup and whenever this changes.
- **yt_dlp**: Settings for yt-dlp
  - **path**: Path to yt-dlp executable
  - **update_interval_seconds**: How often to auto-update yt-dlp (e.g. `24h0m0s`, `0s` to disable)
  - **cookies_browser**: Extract cookies from browser (`firefox` or `chrome`)
  - **cookies_file**: Path to Netscape format cookies file for YouTube
  - **patreon_cookies_file**: Path to Netscape format cookies file for Patreon
  - **extractor_sleep_interval_seconds**: Sleep between extractor requests (e.g. `0s` to disable)
  - **download_throughput_limit**: Limit download speed (e.g. `100K`, `4.2M`)
  - **restrict_filenames**: Use yt-dlp's filename restrictions
  - **cache_dir**: Cache directory used by yt-dlp
- **import_files**: Import videos found in channel folders (default: true). See [Importing Existing Videos](#importing-existing-videos)
- **subtitles**: Subtitle files saved next to new downloads
  - **enabled**: Save subtitles (default: true)
  - **languages**: Comma-separated yt-dlp `--sub-langs` value (default: `en`)
  - **auto_generated**: Fall back to YouTube's automatic captions when a video has no uploaded subtitles in a language (default: true)

  Subtitles are converted to SubRip and written as `<video name>.<lang>.srt`, the most widely supported text subtitle format, which Jellyfin and other media servers load automatically, and are pruned with the video. If YouTube refuses the subtitle request (it rate-limits captions), the video is downloaded without subtitles instead of failing.

### Per-Channel Settings

Each channel can override the global retention with its own retention period and cutoff date:

- **Retention Days**: Keep videos for N days (0 = use global setting)
- **Keep indefinitely (disable pruning)**: Skip automatic pruning for this channel/video entry
- **Cutoff Date**: Only download videos published on or after this date

To delete a single video from a channel, including one that's kept indefinitely, open the channel's video list and use the video's trash button. All files with its ID in their name are removed, and it isn't downloaded again.

Channel monitoring discovery behavior:

- If `cutoff_date` is set: videos on/after `cutoff_date` are eligible for first-time download (cutoff-first backlog behavior)
- If `cutoff_date` is not set: discovery uses `publish_date >= now - retention_days`

Single-entry requested videos are always attempted when present in the list (publish date is not used as a download gate for single entries).
Pruning is based on download age (`now - retention_days`), with per-entry No Prune still respected.
Channel cutoff date is used for channel discovery eligibility and does not trigger pruning by publish date.
For channel entries, videos already downloaded and later pruned are tracked in persistence to prevent re-download loops.

A channel can have a YouTube link, a Patreon link, or both. Everything found through either link goes into the same channel and download folder, and the channel's settings apply to both. Each link is checked on its own, so an error on one doesn't hold up the other, and a link added later gets its own scan back to the cutoff date. Add or remove links with the channel's **Edit** button.

If you already added a creator as two channels, open **Edit** on the one to keep and merge the other into it. Its videos and files move over, and the kept channel's name and settings apply from then on, including its retention. Videos from a channel that was kept indefinitely stay protected from pruning.

When a channel has both links, videos that are on both sites are matched so they aren't stored twice:

- A YouTube video embedded in a Patreon post is an exact match.
- Separate uploads count as the same video when their titles match (ignoring words like "early access", "ad-free", or "uncensored", anywhere in the title), their lengths are within 5 seconds, and they were published within 30 days of each other. Patreon's copy is always preferred: if YouTube's was found first, Patreon's is still downloaded and then replaces it. YouTube's is used when Patreon's can't be: its post is locked, the Patreon link is failing, or it's under 2 minutes long (those are only downloaded on request).
- Less certain matches are downloaded and listed under **Possible Duplicates** on the Channels tab, where you can keep one copy or both.
- If Patreon's copy is marked "uncensored" and YouTube's isn't, their lengths may differ by up to a quarter, since censoring can cut scenes. Up to half counts as a less certain match.
- When you add a Patreon link to a channel, its first scan also looks for uncensored copies of the YouTube videos you already have, even ones from before the cutoff date or retention period. They're downloaded and replace YouTube's. Other posts from before that aren't downloaded.
- Similar titles with clearly different lengths, such as an extended cut, are both kept.

When both copies end up downloaded and they're certainly the same video, ytdm keeps Patreon's and deletes YouTube's, whatever their quality. If ytdm isn't certain, both stay until you choose. Pairs you chose to keep are left alone.

How new channel videos are found:

- ytdm first asks YouTube's RSS feed for the channel (one cheap request).
- YouTube has been answering that feed with `404` for many channels since October 2026. When it does, ytdm falls back to a flat yt-dlp listing of the channel (all tabs: Videos, Live, Shorts, in about one request), then looks up only the videos it has never seen, newest first, stopping at the first one older than the discovery window. Logs show this as `RSS feed unavailable (...), using channel listing` followed by a `Channel listing: N listed, N extracted, N unavailable` summary; it's expected while the feed is down.
- For Patreon, ytdm lists the creator's posts and looks up each one it hasn't seen, newest first, stopping at the first one older than the discovery window. A link's first scan can reach back up to 1000 posts, 50 lookups per check. Posts without a video (text, images, audio) are ignored.
- Posts your account can't view are skipped and tried again after a few hours, or at the next check after new Patreon cookies arrive.
- A YouTube video embedded in a Patreon post is treated as that YouTube video. If the channel already has it, it isn't downloaded again, whichever link found it first. It keeps its YouTube publish date.
- Patreon videos under 2 minutes are listed as pending but only downloaded on request. A post with several videos gives one entry per video, titled `Title (1)`, `Title (2)` and so on.
- Videos that can't be looked up (members-only without a member's cookies, private, region-locked) are skipped without failing the channel check, and retried after a few hours. Upcoming premieres and live streams are picked up once they've aired.
- A big first backlog (e.g. an old cutoff date) is looked up at most 50 videos per check; the rest follows on later checks.

## Importing Existing Videos

Videos you downloaded by other means can be handed over to ytdm. Put them directly in the channel's folder (not a subfolder), and ytdm looks for them every minute, once a file hasn't changed for two minutes. Each one is matched with a video of that channel:

- exactly, when the file name, the file's tags, or its `.info.json` contain the video's ID or address, as with most yt-dlp downloads
- otherwise by title and length, against everything the channel has published on YouTube and its latest 1000 Patreon posts

A matched file is renamed to ytdm's naming along with its `.nfo`, subtitles, and images. Whatever is missing (`.nfo`, thumbnail, subtitles, `.info.json`) is added; files you already had are kept. From then on the video is managed like a download. **That includes retention, counted from the day of the import**: with a 7-day retention, an imported video is deleted a week later. Set the channel to keep videos indefinitely first if you don't want that, or lock individual videos in the channel's video list.

Files without a certain match are looked at again every 6 hours, and right after you add a link to the channel or merge it with another. Until then they are listed under **Files to Import** inside their channel on the Channels tab (**Files to Import Only** shows just the channels that have some), where you can pick a suggestion, paste the video's address, leave the file alone, or delete it.

If a file is another copy of a video ytdm already has, **the one of higher quality is kept and the other is deleted**, along with its companion files. Quality is compared by resolution, then frame rate, then video bitrate (allowing for more efficient codecs like AV1); differences under 10% don't count. When there's no real difference, ytdm's copy stays. This ignores the channel's quality setting: a 1080p file replaces a 480p download. If the copies differ in length by more than 5 seconds, can't be compared, or only one is marked "uncensored", both are kept and listed under **Files to Import** in the channel for you to choose. If you keep both there, retention still removes them together when your file's name contains the video's ID.

Matching by title needs `ffprobe`, which comes with ffmpeg. Turn the whole feature off with **Import videos already in channel folders** in the configuration (`import_files`).

## Cookie Support

YouTube may require authentication to avoid rate limiting, and Patreon needs it for anything that isn't public. Each site's cookies are stored separately (`data/cookies.txt` and `data/cookies-patreon.txt`), and saving one site's cookies never touches the other's. Three options:

### 1. Browser Cookies (Automatic)
Select browser in the Configuration tab. Requires the browser to be running and logged into the sites you download from.

### 2. Paste Cookies (Manual)
1. Export cookies using a browser extension (Cookie Editor, etc.)
2. Paste Netscape format cookies in the YouTube or Patreon box in the Configuration tab
3. Click the save button under that box. Only that site's cookies are saved, so an export with every site's cookies works in either box

Example format:
```
# Netscape HTTP Cookie File
.youtube.com	TRUE	/	TRUE	1805237469	COOKIE_NAME	cookie_value
```

### 3. Browser Extension Cookie Sync (Automatic, Recommended)

The **ytdm Cookie Sync** extension runs in the background of your everyday browser and checks your YouTube cookies on a configurable interval (default every 30 minutes) and about a minute after YouTube rotates your session. It pushes them to ytdm only when they've changed since its last successful push, which it tracks with a stored hash. This keeps the cookies fresh, so you never have to re-export them by hand. Turn on **Also sync Patreon cookies** in its settings to do the same for Patreon. It only pushes while you're signed in to a site, so signing out never wipes the cookies already on the server.

Install it from the web UI: **Configuration → Cookies** has install buttons for both browsers (the one you're using is highlighted), with step-by-step instructions. ytdm serves the extension itself, so there is nothing to fetch from GitHub.

- **Firefox** (140+): click **Install for Firefox**, allow the site to install an add-on, then click **Add**. It's signed by Mozilla as an unlisted (self-distributed) add-on. If Firefox saves the `.xpi` instead of offering to install it, open `about:addons`, click the gear icon, choose **Install Add-on From File...**, and pick it. Official images and release binaries include the signed add-on; builds made without the AMO signing secrets (including local `go build`s) link to the copy on the [`latest` release](https://github.com/FizzyGalacticus/ytdm/releases/download/latest/ytdm-cookie-sync-firefox.xpi) instead.
- **Chrome / Chromium / Edge / Brave** (120+): click **Download for Chrome, Edge, or Brave**. These browsers only install packaged extensions from their own stores, so this one is loaded unpacked: unzip it somewhere permanent, open `chrome://extensions`, turn on **Developer mode**, click **Load unpacked**, and pick the unzipped folder. To update, unzip the new version over it and click the reload icon on the extension.

- **Firefox without the signed add-on:** the web UI also offers an unsigned build (`ytdm-cookie-sync-firefox-unsigned.zip`). Any Firefox can load it from `about:debugging#/runtime/this-firefox` → **Load Temporary Add-on...**, but Firefox removes temporary add-ons when it restarts, so cookies stop syncing until it's loaded again. Firefox Developer Edition, Nightly, and ESR can install it permanently after setting `xpinstall.signatures.required` to `false` in `about:config`; regular Firefox ignores that setting.

The same packages are also attached to the rolling [`latest` release](https://github.com/FizzyGalacticus/ytdm/releases/tag/latest).

Setup:

1. After install, the settings page opens and scans your network for ytdm. It tries `localhost`, hostnames like `ytdm.local`, and common home subnets on port 8080. Click **Use** next to your server, or type the address you open the web UI at (it's also shown under Configuration → Cookies in the web UI). If ytdm runs on a different port or an unusual subnet, set them under **Discovery options**.
2. Approve the permission prompt for the server's address.
3. That's it. The toolbar popup shows the last sync and has a **Sync now** button, and a red `!` badge means the last sync failed. The ytdm web UI shows when cookies were last updated and by whom.

**Adding videos from YouTube:** the extension also lets you add videos to ytdm with one click. A video is added to ytdm's individual videos, or filed under its channel if you already track that channel. Adding a video ytdm already has is harmless and just shows **Already in ytdm**. For Patreon, add a post's address on the web UI's Videos tab.

- **From feeds, search, channel pages, and the sidebar:** hover a video thumbnail and click the **+** in its top-left corner. The video isn't opened; the **+** turns into a check mark (or `!` with the reason on hover, if it failed).
- **On a video's page:** click **Add to ytdm** next to **Subscribe** (on Shorts, or if YouTube's layout changes, it floats in the bottom-left corner).
- **Right-click:** choose **Add to ytdm** on any video link on YouTube, or **Add this video to ytdm** on a video page. This works even if YouTube changes its layout and the buttons stop appearing, and the result shows as a short notice at the bottom of the page.

The buttons can be turned off in the extension settings; the right-click menu is always available.

Notes:

- `/api/cookies` has no authentication, and cookies travel over plain HTTP unless ytdm is behind TLS. Only point the extension at a ytdm instance on a network you trust.
- If several people run the extension against the same server, the last push wins.
- Because unchanged cookies aren't re-pushed, changes made on the server side won't be undone until your browser's cookies next change. That includes clearing cookies. Use **Sync now** in the popup to push immediately.
- Cookies are read from the browser's default cookie store (not Firefox containers or private windows).

Building it yourself: `task extension:build` writes unpacked builds and zips to `extension/dist/`, `task test:extension` runs its tests, and `task extension:run:firefox` / `task extension:run:chrome` open a throwaway browser profile with it loaded. For a temporary Firefox install, load `extension/dist/firefox/manifest.json` from `about:debugging`.

Release signing: CI signs the Firefox build through [AMO](https://addons.mozilla.org/developers/addon/api/key/) when the `AMO_JWT_ISSUER` and `AMO_JWT_SECRET` repository secrets are set, and only re-signs on pushes that change `extension/` (AMO signs each version once); otherwise it reuses the signed copy from the `latest` release. It places that `.xpi` in `extension/signed/` before building the image and binaries, which embed it. To bundle one in your own build, put a signed `ytdm-cookie-sync-firefox.xpi` there before `go build`.

## Database

ytdm stores channels and videos in SQLite (`data/data.db`) by default and needs nothing else to run. It can use PostgreSQL instead, configured with environment variables:

| Variable | Purpose |
| --- | --- |
| `YTDM_POSTGRES_DATABASE` | Database name. **Required** for Postgres: ytdm never assumes a default database. |
| `YTDM_POSTGRES_HOST`, `YTDM_POSTGRES_PORT` | Server (default `localhost`, `5432`) |
| `YTDM_POSTGRES_USER`, `YTDM_POSTGRES_PASSWORD` | Credentials |
| `YTDM_POSTGRES_SSLMODE` | `disable`, `require` (driver default), `verify-ca`, or `verify-full` |
| `YTDM_POSTGRES_SCHEMA` | Optional schema for ytdm's tables instead of the database's default (normally `public`); created if missing |
| `YTDM_POSTGRES_URL` | Alternative to the variables above: `postgres://user:password@host:5432/database?sslmode=disable`. Must include the database name. |
| `YTDM_DB_DRIVER` | `sqlite` or `postgres`. Optional: setting any Postgres variable selects Postgres, and `sqlite` forces SQLite even when they are set. |
| `YTDM_SQLITE_PATH` | SQLite file (default `data/data.db`) |

Postgres is never required, and ytdm always starts:
- **Which database is used:** `YTDM_DB_DRIVER` if set; otherwise the choice saved in `data/database.json` (written by a migration, or the first time ytdm runs on Postgres); otherwise Postgres if it's configured, unless an existing `data/data.db` is present. Adding Postgres settings never strands existing SQLite data: ytdm keeps using it and points you to the migrate button.
- **Postgres unavailable:** if Postgres is meant to be used but its settings are incomplete, or the server still can't be reached after about 30 seconds of retries, ytdm runs on a temporary `data/fallback.db` and shows a *Database fallback* warning. It deliberately doesn't reuse an old `data.db`, which could hold pre-migration data. When Postgres is back on a later start, anything added during the outage is merged in automatically: new rows are added and video statuses only move forward, nothing is overwritten. The fallback file is then kept as `fallback.db.merged-<timestamp>`.
- **Connection details changed:** `data/database.json` records which Postgres database (host, port, database, schema) holds the data. If the settings now point at a different database that's empty, ytdm says so in Configuration > Database instead of silently looking like your data is gone.
- **Schema migrations** run automatically, each in its own transaction, are safe to re-run after a crash or a lost migration record, and are locked so two instances starting together can't collide. A database touched by a newer ytdm version only logs a warning.

The schema is created and migrated automatically on startup for either backend. `config.json` and `cookies.txt` stay files in `data/` either way.

On PostgreSQL, reads run in parallel over a small connection pool (up to 8 connections), so the web UI, channel checks, and download workers don't wait on each other the way they do on SQLite's single connection. Writes are still applied one at a time, exactly as on SQLite, so behavior is identical on both backends.

### Moving between SQLite and PostgreSQL

**From the web UI:** Configuration > Database has *Migrate to PostgreSQL* and *Migrate to SQLite* buttons. The migration runs while ytdm is up: writes pause for a moment while data is copied, then ytdm switches to the new database without a restart and keeps using it after restarts. The old database is left as it was. Choose a mode:
- **Merge** (default): works whatever the target already holds. Channels and videos are matched by their YouTube or Patreon IDs; ones only in the target are kept, and for ones in both, the current database's settings win. A video's status never goes backwards (pending < downloaded < pruned), so nothing already downloaded or pruned gets downloaded again. Merging twice is harmless.
- **Replace:** deletes everything in the target, then copies the current database exactly.

Migrating to Postgres needs its connection settings in the environment (restart after adding them). If `YTDM_DB_DRIVER` is set, the UI won't switch away from that backend, since it would win again on the next start.

**From the command line** (with ytdm stopped):

```bash
# SQLite -> PostgreSQL (reads data/data.db, writes to the Postgres from the env vars)
YTDM_POSTGRES_HOST=db YTDM_POSTGRES_USER=ytdm YTDM_POSTGRES_PASSWORD=secret YTDM_POSTGRES_DATABASE=ytdm \
  ./ytdm migrate-db --to postgres

# PostgreSQL -> SQLite, wiping data/data.db first
YTDM_POSTGRES_URL=postgres://ytdm:secret@db:5432/ytdm ./ytdm migrate-db --to sqlite --mode replace

# In Docker
docker compose run --rm ytdm ./ytdm migrate-db --to postgres
```

`--mode` is `merge` (default) or `replace` (`--overwrite` is the same as `--mode replace`). The destination becomes the database ytdm opens on its next start. `--sqlite-path` and `--postgres-url` override the environment. Unlike startup, `migrate-db` never falls back: it fails if the Postgres settings are missing or invalid.

## Notifications

ytdm can send a webhook notification when something happens. Configure it in **Configuration > Notifications** in the web UI, or in the `notifications` section of `data/config.json`.

### Events

| Event | Sent when |
| --- | --- |
| `video.downloaded` | A new video finished downloading and is available |
| `video.pending` | A channel picked up a new video it won't download automatically (auto-download is off, or the video is under 2 minutes). A scan that finds many at once sends one summary instead (`pending_summary_threshold`, default 5). |
| `download.failed` | A download attempt failed |
| `cookies.expired` | yt-dlp failed in a way that suggests a site's cookies are missing or expired ("confirm you're not a bot", login required, ...), or Patreon ended the stored session. `{{.Site}}` is `YouTube` or `Patreon`. |
| `channel.check_failed` | A channel's feed couldn't be fetched |

Each webhook subscribes to any subset of events (no list means all of them). Failure alerts (`download.failed`, `cookies.expired`, `channel.check_failed`) repeat at most once per `repeat_cooldown` (default `6h`) for the same video, channel, or cookies problem.

Who gets notified:
- **Channels**: each channel has a *Send notifications* toggle (`disable_notifications` in the API). It covers that channel's downloaded, pending, and failure events.
- **Individually tracked videos**: one global switch, `individual_videos` (default on).
- `cookies.expired` isn't tied to a channel or video and goes to every subscribed webhook.

### ntfy

Set `type` to `ntfy` (the default) and `url` to the topic URL. Images are automatic, with nothing to configure: each notification shows the video's thumbnail, or the channel's picture when there's no video (e.g. a failed channel check), with the channel's picture as the icon. Tapping opens the video. Notifications can also carry:
- **Image delivery** (optional): `attachment` is `url` (attach the automatic image by URL, the default), `upload` (upload the downloaded thumbnail file instead, which needs attachments enabled on the ntfy server; falls back to `url` when there's no file), or `none`.
- **Action buttons**: up to 3 `view` (open a URL or app deeplink) or `http` (send a request) buttons.
- **Auth**: `token` (access token) or `username`/`password`.
- **Priority, tags/emoji, markdown**, and a custom tap URL (`click`).

```json
"notifications": {
  "individual_videos": true,
  "app_url": "https://ytdm.example.com",
  "repeat_cooldown": "6h0m0s",
  "pending_summary_threshold": 5,
  "webhooks": [
    {
      "name": "Phone",
      "type": "ntfy",
      "url": "https://ntfy.sh/my-ytdm-topic",
      "token": "tk_...",
      "events": ["video.downloaded", "video.pending", "cookies.expired"],
      "template": {
        "actions": [
          { "action": "view", "label": "Open in YouTube app", "url": "vnd.youtube://{{.VideoID}}" },
          { "action": "http", "label": "Refresh Jellyfin", "url": "https://jellyfin.example.com/Library/Refresh", "method": "POST",
            "headers": { "X-Emby-Token": "..." }, "clear": true }
        ]
      },
      "event_templates": {
        "cookies.expired": { "priority": 5, "click": "{{.AppURL}}" }
      }
    }
  ]
}
```

### Generic JSON webhooks

Set `type` to `json` to `POST` the event as JSON to any URL, with optional `headers`, `token` (Bearer), or `username`/`password`. The body has the event fields below in snake_case (`event`, `channel_name`, `video_id`, `video_url`, `thumbnail_url`, `image_url`, `error`, ...) plus `rendered_title`, `rendered_message`, and `rendered_click`.

### Templates

Title, message, tap URL, icon, and action URLs/bodies are [Go templates](https://pkg.go.dev/text/template). Available fields: `{{.Event}}`, `{{.Title}}`, `{{.VideoID}}`, `{{.VideoURL}}`, `{{.ThumbnailURL}}`, `{{.ImageURL}}` (the automatic image), `{{.PublishDate}}`, `{{.ChannelID}}`, `{{.ChannelName}}`, `{{.ChannelURL}}`, `{{.ChannelThumbnailURL}}`, `{{.Error}}`, `{{.Count}}`, and `{{.AppURL}}`.

`template` applies to every event and `event_templates` overrides it for one event. Any field left empty falls back to the built-in message for that event. An action button whose URL renders empty (e.g. `{{.VideoURL}}` on a cookies alert) is left out.

Use **Send test** in the UI (or `POST /api/notifications/test`) to send a sample based on the most recently downloaded video.

## API Endpoints

### Channels
- `GET /api/channels` - List all channels
- `POST /api/channels` - Add a channel
- `POST /api/channels/{id}/links` - Add a link to a channel: `{"url": "https://www.patreon.com/creator"}`
- `POST /api/channels/{id}/merge` - Move another channel into this one: `{"from": "<channel id>"}`. They can't both have a link for the same site
- `DELETE /api/channels/{id}/links/{source}` - Remove a channel's `youtube` or `patreon` link. Its downloaded videos are kept, and its pending ones are dropped
- `DELETE /api/channels/{id}` - Remove a channel
- `DELETE /api/channels/{id}/videos/{videoId}` - Delete one of a channel's downloaded videos, files included. It isn't downloaded again

### Duplicates
- `GET /api/duplicates` - Pairs of videos that may be the same one
- `POST /api/duplicates` - Answer one: `{"video_ids": ["a", "b"], "keep": "a"}` deletes b's files and treats both as one video; without `keep`, both stay

### Imports
- `GET /api/imports` - Video files in channel folders that need a decision, with suggested matches or the video they duplicate
- `POST /api/imports` - Decide about one: `{"channel_id": "...", "name": "<file>", "action": "match", "video": "<address or ID>"}`. Other actions: `replace` (use the file and delete ytdm's copy), `delete`, `ignore`
- `POST /api/imports/scan` - Look for files now, including undecided ones

### Videos
- `GET /api/videos` - List all videos
- `POST /api/videos` - Add a YouTube video or Patreon post (re-adding one that's already tracked is a no-op that returns `"already_tracked": true`)
- `DELETE /api/videos/{id}` - Remove a video

- `PUT /api/channels/{id}` - Update channel settings, including `disable_notifications`
- `PUT /api/videos/{id}` - Update video settings

### Configuration
- `GET /api/config` - Get configuration (includes `notifications` and the list of `notification_events`)
- `PUT /api/config` - Update configuration (send a `notifications` object to replace the notification settings)

### Database
- `GET /api/database` - Active database, Postgres configuration status, and any fallback warning or notice
- `POST /api/database/migrate` - Migrate the running app to the other database: `{"to": "postgres"|"sqlite", "mode": "merge"|"replace"}`

### Notifications
- `POST /api/notifications/test` - Send a test notification. Body: `{"index": 0}` for a saved webhook, `{"webhook": {...}}` for unsaved settings, or empty for every saved webhook

### Cookies
- `POST /api/cookies` - Save cookies: `{"cookie_text": "<netscape cookies>", "source": "Firefox extension"}` (`source` is optional and defaults to `web UI`). The text may hold YouTube cookies, Patreon cookies, or both; only the sites it contains are replaced. Add `"site": "youtube"` or `"site": "patreon"` to save only that site's, and get an error if the text has none
- `POST /api/cookies/clear` - Clear all cookies, or one site's with `{"site": "patreon"}`

### Browser Extension
- `GET /api/extension` - Bundled extension version and download URLs (`chrome_url`, `firefox_url`, `firefox_unsigned_url`, and `firefox_bundled`, false when the Firefox link points at the GitHub release)
- `GET /extension/ytdm-cookie-sync-chrome.zip` - Chrome/Edge/Brave package, to load unpacked
- `GET /extension/ytdm-cookie-sync-firefox.xpi` - Mozilla-signed Firefox add-on (only in builds that bundle it)
- `GET /extension/ytdm-cookie-sync-firefox-unsigned.zip` - Unsigned Firefox build, for temporary loading or Firefox editions that allow unsigned add-ons

### Status
- `GET /api/status` - Service status (includes `cookies` with `updated_at` and `updated_by` per site; `cookies_updated_at` and `cookies_updated_by` are YouTube's)
- `GET /api/ping` - Lightweight identity check (`{"app": "ytdm"}`, CORS open) used by the extension's server discovery

- `GET /api/status` - Service status (`uptime`, `uptime_seconds`, `started_at`, cached `yt_dlp_version`, ...)
- `GET /api/downloads` - Queued and running downloads with live progress (`phase` is `queued`, `downloading` or `processing`; `percent` is null while the size is unknown)
- `GET /api/downloads/recent?limit=50` - Videos currently downloaded (from channels and individually tracked), most recent first, with their channel or uploader. `limit` defaults to 50, max 500. Shown in the web UI's **Downloads** tab.
- `GET /api/logs` - Recent logs
  - Optional query params: `scope_type=channel|video`, `scope_id=<id>`

### Health
- `GET /health` - Health check for Docker/orchestrators. Returns `200` with `"status": "ok"` (or `"degraded"` plus `warnings` when, for example, PostgreSQL is unreachable and ytdm is on its fallback database) and `503` with `"status": "fail"` when the database doesn't answer, the download directory isn't writable, yt-dlp can't be run, or the scheduler has stopped ticking. Each component is listed under `checks`. It never starts yt-dlp, so it's cheap to poll.

## Directory Structure

```
ytdm/
├── data/
│   ├── config.json      # Application configuration
│   ├── data.db          # Channel/video state (SQLite; unused with PostgreSQL)
│   ├── cookies.txt      # YouTube cookies
│   └── cookies-patreon.txt # Patreon cookies
├── downloads/           # Downloaded videos (organized by channel)
├── static/
│   ├── index.html      # Web UI
│   └── app.js          # UI JavaScript
├── *.go                # Source files
├── *_test.go           # Test files
├── Dockerfile
├── docker-compose.yml
└── run-local.sh        # Local run script
```

## Testing

```bash
# Run all tests
go test -v ./...

# Run specific test suite
go test -v -run TestStorage
go test -v -run TestConfig
go test -v -run TestVideoInfo

# Also run the storage suite against PostgreSQL (each test gets its own schema)
YTDM_TEST_POSTGRES_URL='postgres://user:pass@localhost:5432/ytdm_test?sslmode=disable' go test ./storage
```

## Development

yt-dlp runs as a subprocess.

**Dependencies:** keep third-party Go modules to an absolute minimum. Prefer the standard library, and add a module only when the alternative is reimplementing something substantial (a database driver, for example), choosing the option with the fewest transitive dependencies. Today the only direct dependencies are the two database drivers: `modernc.org/sqlite` (pure-Go SQLite) and `github.com/lib/pq` (pure-Go PostgreSQL, no dependencies of its own). Notifications, templating, and HTTP all use the standard library.

Common workflows are in the [Taskfile](https://taskfile.dev) (`task --list` shows them all):

```bash
task check                  # fmt, vet, Go + extension tests, extension lint (what CI runs)
task test:go -- -run TestConfig
task run                    # build and run locally
task extension:build        # build the browser extensions into extension/dist/
task extension:run:firefox  # throwaway Firefox profile with the extension loaded
task docker:up              # rebuild and start with docker compose
```

**Project structure:**
- `main.go` - Entry point and lifecycle management
- `config.go` - Configuration with thread-safe operations
- `storage/` - Persistent data management (SQLite and PostgreSQL)
- `database.go` - Database selection from env vars and `ytdm migrate-db`
- `notify.go` - Webhook notifications (ntfy and JSON)
- `downloader.go` - yt-dlp wrapper
- `scheduler.go` - Background task scheduling
- `api.go` - REST API and web server
- `updater.go` - yt-dlp auto-updater

## Auto-Update Feature

**yt-dlp** automatically updates itself to the latest version:
- Default: Updates every 24 hours
- Configurable via web UI or API
- Set to 0 to disable auto-updates
- Uses yt-dlp's built-in self-update mechanism (`yt-dlp -U`)

**ffmpeg** updates require rebuilding the Docker image:
```bash
docker build -t ytdm:latest --no-cache .
```

## API Endpoints

### Channels

- `GET /api/channels` - List all channels
- `POST /api/channels` - Add a new channel
  ```json
  {
    "name": "Channel Name",
    "url": "https://youtube.com/@channelname",
    "retention_days": 60,
    "cutoff_date": "2024-01-01T00:00:00Z"
  }
  ```
  - `url` is a YouTube channel or a Patreon creator's page.
  - `cutoff_date` (optional): Don't download videos published before this date
  - `links` (optional, instead of or along with `url`): `[{"url": "https://youtube.com/@channelname"}, {"url": "https://www.patreon.com/creator"}]`, at most one per site
- `POST /api/channels/{id}/links` and `DELETE /api/channels/{id}/links/{source}` - Add or remove a link
- `DELETE /api/channels/{id}` - Remove a channel
- `DELETE /api/channels/{id}/videos/{videoId}` - Delete one of a channel's downloaded videos, files included. It isn't downloaded again

### Videos

- `GET /api/videos` - List all videos
- `POST /api/videos` - Add a new video
  ```json
  {
    "title": "Video Title",
    "url": "https://youtube.com/watch?v=VIDEO_ID",
    "retention_days": 90
  }
  ```
  - `url` is a YouTube video or a Patreon post (`https://www.patreon.com/posts/...`).
  - `added_date` is set automatically when omitted.
  - Re-adding a video that's already tracked (individually, or downloaded/pruned under a tracked channel) changes nothing and returns `"already_tracked": true` with a message.
- `DELETE /api/videos/{id}` - Remove a video

### Configuration

- `GET /api/config` - Get current configuration
- `PUT /api/config` - Update configuration
  ```json
  {
    "check_interval_seconds": 600,
    "retention_days": 60
  }
  ```

### Status

- `GET /api/status` - Get service status
- `GET /api/downloads` - Get queued and running downloads with progress
- `GET /api/downloads/recent` - Get recently downloaded videos (`limit`, default 50)
- `GET /api/logs` - Get recent logs (supports `scope_type` and `scope_id` filters)
- `GET /health` - Health check (see above)

## Directory Structure

```
ytdm/
├── main.go              # Entry point
├── config.go            # Configuration management
├── storage.go           # Persistent data storage
├── downloader.go        # yt-dlp wrapper
├── scheduler.go         # Background task scheduler
├── api.go               # REST API handlers
├── static/
│   └── index.html       # Web interface
├── Dockerfile           # Docker build configuration
├── .dockerignore        # Docker ignore file
└── README.md           # This file
```

## File Organization

Downloaded videos are organized by channel, named so a Jellyfin/Kodi **TV Shows** library treats each channel as a series and each upload as its own episode:
```
/downloads/
├── Saturday_Night_Live/
│   ├── S2026E1011042913 CopTalkShowSNL-RbXnGCrYNKs.mp4
│   ├── S2026E1011042913 CopTalkShowSNL-RbXnGCrYNKs.nfo        # episode metadata (title, air date, plot)
│   ├── S2026E1011042913 CopTalkShowSNL-RbXnGCrYNKs.jpg        # thumbnail
│   ├── S2026E1011042913 CopTalkShowSNL-RbXnGCrYNKs.info.json  # yt-dlp metadata
│   └── ...
└── Channel_Name_2/
    └── ...
```

- The ID at the end of a name is YouTube's, or `patreon-<post number>` for a Patreon video.
- The season is the upload year and the episode number is the upload time (`MMDDhhmmss`, UTC), so several uploads on the same day don't collapse into one episode. (Jellyfin identifies date-named files by air date alone and merges same-day uploads into "versions" of a single episode.) Videos without an upload time get a stable per-video number for the time-of-day digits.
- The `.nfo` is named after the video file, which is what Jellyfin reads, and uses Jellyfin/Kodi's `<episodedetails>` format. Its local `<thumb>` is an absolute path as the media server sees it (see `media_server_download_dir`).
- Videos downloaded before this naming (`YYYY-MM-DD <Title>-<id>.mp4`, with `.info.nfo` metadata) are left exactly as they are, so media servers don't re-index them as new items. ytdm still tracks, checks and prunes them; all file matching is by video ID.
- For `mp4`, H.264 video and AAC audio are preferred over AV1/VP9 and Opus so files play directly on practically every player and Jellyfin client; YouTube only offers H.264 up to 1080p, so `best` quality with `mp4` tops out there. `webm`/`mkv` keep yt-dlp's default preference.
- The downloaded file is renamed after yt-dlp finishes, so the `file_name_pattern` setting only affects yt-dlp's temporary name.

## Logging

All operations are logged to stdout, including:
- Video downloads
- Removal of old videos
- API requests
- Configuration changes
- Errors and warnings

The web UI logs tab supports:
- Color-coded channel/video scoped log lines
- Structured filtering by channel or individual video entry
- Jump-to-logs actions from the Channels and Videos views
- Channel-scoped lifecycle visibility including feed checks, download attempts, download outcomes, and channel prune events

Metadata lookups prioritize non-yt-dlp sources first (for example, YouTube oEmbed) and only fall back to yt-dlp when required.

## Error Handling

The service is designed to handle errors gracefully:
- Failed downloads don't stop other downloads
- API errors return proper HTTP status codes
- Service continues running even if individual operations fail
- Automatic retry on transient failures

## Graceful Shutdown

The application handles system signals (SIGINT/SIGTERM) gracefully:
- **In-progress downloads**: Always complete before shutdown
- **Pending work**: Skipped to speed up shutdown
- **Timeout**: 5-minute maximum wait for downloads to finish
- **Clean exit**: All resources properly released

When you press Ctrl+C or send a termination signal:
1. Service stops accepting new download tasks
2. In-progress downloads are allowed to complete
3. Once all downloads finish, service exits cleanly
4. If downloads take longer than 5 minutes, forces exit

## Testing

The project includes comprehensive unit tests covering utility functions, storage operations, configuration management, and skip detection logic.

### Running Tests

```bash
# Run all tests
go test ./...

# Run with verbose output
go test -v ./...

# Run specific tests
go test -v -run TestSanitizeFilename

# Run with coverage report
go test ./... -cover

# Generate detailed coverage report
go test ./... -coverprofile=coverage.out
go tool cover -func=coverage.out

# View coverage in browser
go tool cover -html=coverage.out
```

## License

MIT License
