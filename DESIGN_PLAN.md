# Architecture & Implementation Plan: `unmanic.go` Unified ARR + Transcode Pipeline

## 1. Objective & System Replacement Scope
Replace Sonarr and Radarr with a unified, pure-Go pipeline built directly onto the existing `unmanic.go` codebase. This single service owns the entire lifecycle from media request ingestion through Usenet grabbing, 720p H.264/AAC MP4 software transcoding, atomic drive placement, and Jellyfin/Seerr library synchronization—eliminating external path drift and post-transcode re-download loops.

### Existing Homelab Topology & Constraints
- **Node 1 (`Plex` — Dell Precision 5810, 14-core Xeon, 64GB RAM):** Runs TV show transcoding workers, Seerr (`:5055`), Prowlarr (`:9696`), SABnzbd, and Jellyfin (`:8096`).
- **Node 2 (`Home One` — Dell Precision 7820, dual 18-core Xeon Gold 6240, 64GB RAM):** Connected via 10GbE DAC (`10.10.10.1` <-> `10.10.10.2`). Runs Movie transcoding workers.
- **Storage Layout:** Dedicated internal drives for Movies, TV Shows, and Staging/Backup (`/mnt/backup`).
- **Transcode Standard:** CPU software encoding via FFmpeg to **720p H.264 / AAC `.mp4`** (with H.265 fallback where configured). Edge-case failures route to the Dell Inspiron 3593 QSV fallback queue.

---

## 2. Core Go Dependencies (`go.mod`)
Already pulled / required packages:
- `golift.io/starr` & `golift.io/starr/prowlarr` — Prowlarr API v1 client (`Search`, release structs, indexer communication).
- `github.com/razsteinmetz/go-ptn` — Release filename parser (title, year, season, episode, resolution, codec, group).
- `github.com/mattn/go-sqlite3` — Embedded SQLite state engine (requires `CGO_ENABLED=1`, `WAL` mode enabled).
- Standard Library: `net/http`, `encoding/json`, `context`, `os/exec`, `path/filepath`, `sync`.

---

## 3. End-to-End Pipeline Flow
1. **Discovery & Request Ingestion (Seerr -> `unmanic.go`)**
   - **Webhook Receiver (`POST /webhook/seerr`):** Accepts Seerr JSON payloads (`MEDIA_APPROVED`, `MEDIA_AUTO_APPROVED`) containing `media.media_type`, `media.tmdbid`, `media.tvdbid`, `media.imdbid`, `request.request_id`, and `extra` (requested seasons).
   - **Fallback Poller (Every 10 min):** Queries `GET http://<seerr>:5055/api/v1/request?filter=approved&take=50` with `X-Api-Key` so requests missed during restarts are never dropped.
   - **Metadata Enrichment:** Calls `GET /api/v1/movie/{tmdbId}` or `GET /api/v1/tv/{tmdbId}` (and `/api/v1/tv/{tmdbId}/season/{seasonNumber}`) on Seerr to resolve canonical title, release year, episode list, and `airDate` (filtering out unreleased episodes where `airDate > now()`).

2. **Indexer Search & Release Selection (`unmanic.go` -> Prowlarr)**
   - Queries Prowlarr (`GET /api/v1/search`) using ID-based queries first (`{TmdbId:12345}` for movies; `{TvdbId:67890}` + season/episode tokens for TV), falling back to sanitized `Title + Year` / `Title + S01E02` queries only if an indexer returns zero ID hits.
   - Parses candidate titles with `go-ptn` and filters out blocked/junk releases (CAM, TS, hardcoded subs, passworded/corrupt flags, >15GB bloat remuxes when a clean 1080p WEB-DL exists).
   - Checks `grab_history` in SQLite by `guid` / `infoHash` so failed/DMCA'd NZBs are never re-grabbed.

3. **Download Execution & Monitoring (`unmanic.go` -> SABnzbd)**
   - Pushes selected NZB URLs to SABnzbd (`api?mode=addurl`) tagged with category `unmanic-movies` or `unmanic-tv` and stores the `nzo_id` in SQLite `active_grabs`.
   - Polls SABnzbd `queue` and `history` every 15 seconds:
     - On **Completed**: Hands off the extracted staging path directly to the `unmanic.go` transcode queue (Movies -> `Home One` worker; TV -> `Plex` worker).
     - On **Failed / Missing Articles**: Marks the `guid` as `dead` in SQLite and immediately re-triggers search for the next-best release.

4. **Transcode, Atomic Move & Library Sync (`unmanic.go` -> Storage -> Jellyfin -> Seerr)**
   - **Transcode:** Encodes staged input to `.tmp.mp4` (720p H.264/AAC), validates stream integrity and non-zero duration via `ffprobe`, and deletes the staging source only after `ffprobe` passes.
   - **Canonical Naming & Atomic Move:**
     - Movies: `/mnt/movies/<Title> (<Year>)/<Title> (<Year>).mp4`
     - TV: `/mnt/tv/<Show Title> (<Year>)/Season 01/<Show Title> - S01E01 - <Episode Title>.mp4`
   - **State Lock:** Marks the movie or episode `fulfilled` in SQLite `fulfilled_media`. **Rule:** Never re-evaluate disk bitrate/resolution to trigger upgrades once marked `fulfilled`, preventing infinite 720p re-download loops.
   - **Downstream Refresh:**
     - Calls `POST http://192.168.10.171:8096/Library/Refresh` (with `X-Emby-Token`) on Jellyfin.
     - Triggers Seerr's Jellyfin sync (`POST http://<seerr>:5055/api/v1/settings/jobs/jellyfin-recent-scan/run`) so Seerr flips the request status to `AVAILABLE`.

---

## 4. SQLite Schema (`media_orchestrator.db`)
Enable `PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;` on startup:

```sql
CREATE TABLE IF NOT EXISTS wanted_items (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    seerr_request_id INTEGER,
    media_type TEXT NOT NULL,           -- 'movie' | 'tv'
    tmdb_id INTEGER NOT NULL,
    tvdb_id INTEGER,
    imdb_id TEXT,
    title TEXT NOT NULL,
    year INTEGER,
    season INTEGER DEFAULT 0,
    episode INTEGER DEFAULT 0,
    episode_title TEXT,
    air_date TEXT,
    status TEXT NOT NULL DEFAULT 'wanted', -- 'wanted' | 'grabbed' | 'transcoding' | 'fulfilled' | 'failed'
    retry_count INTEGER DEFAULT 0,
    next_search_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(media_type, tmdb_id, season, episode)
);

CREATE TABLE IF NOT EXISTS grab_history (
    guid TEXT PRIMARY KEY,
    wanted_id INTEGER NOT NULL,
    indexer_id INTEGER,
    release_title TEXT NOT NULL,
    sab_nzo_id TEXT,
    status TEXT NOT NULL,               -- 'sent' | 'completed' | 'failed'
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(wanted_id) REFERENCES wanted_items(id)
);

CREATE TABLE IF NOT EXISTS transcode_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    wanted_id INTEGER NOT NULL,
    source_path TEXT NOT NULL,
    dest_path TEXT NOT NULL,
    worker_node TEXT NOT NULL,          -- 'plex' | 'home-one' | 'inspiron-qsv'
    status TEXT NOT NULL DEFAULT 'queued', -- 'queued' | 'running' | 'verifying' | 'done' | 'error'
    error_msg TEXT,
    started_at DATETIME,
    finished_at DATETIME,
    FOREIGN KEY(wanted_id) REFERENCES wanted_items(id)
);
```

---

## 5. Milestone 6 — Granular *arr-Grade UI & Live SSE

### 5.1 Visual Language & Persistent Shell (`web/templates/layout.html` + `web/static/app.css`)
- **Strict Dark-Mode *arr Palette:**
  - Background `#0f172a` (slate-900); fixed left sidebar (`240px`) and sticky top action bar (`56px`) in `#1e293b` (slate-800) with `1px solid #334155` (slate-700) borders; cards/tables `#1e293b` with `#263349` row hover.
  - Accent `#38bdf8` (sky-400) for active tabs, progress bars, primary actions.
  - Status pills: Fulfilled/Available `#10b981`, Transcoding/Downloading `#38bdf8` (live pulse), Wanted/Queued `#f59e0b`, Failed/Dead/Missing `#ef4444`.
- **Zero Full-Page Reloads:** vendor `htmx.min.js`, `sse.js`, `alpine.min.js` into `web/static/`; embed `web/templates/*` + `web/static/*` through `web/embed.go` (no Node/npm). Sidebar links `hx-get="/ui/tab/<name>"` → `#main-viewport` with `hx-swap="innerHTML"` + `hx-push-url="true"`. Root SSE wrapper (`hx-ext="sse" sse-connect="/events"`) streams HTML fragments from `internal/web/sse.go` (`stats-bar`, `worker-<id>`, `queue-update`, `activity-item`).
- **Top Bar & Slide-Over Drawer (`#detail-drawer`):** live node indicators (Plex 10.10.10.2, Home One 10.10.10.1, Inspiron-QSV), debounced quick search (`hx-get="/ui/search"`, `hx-trigger="keyup changed delay:300ms"`), global triggers (Sync Seerr Now, Search All Wanted, Pause/Resume Workers). Clicking a media/job/history row opens the right-side drawer with metadata, season/episode status, grab history, FFmpeg args/logs and ffprobe details.

### 5.2 Sidebar Tabs & *arr Functionality
- **Dashboard (`/ui/tab/dashboard`):** four live KPI cards (Active Transcodes `running/max` per node; Pipeline Backlog `wanted+grabbed+queued`; Storage Reclaimed GB saved + %; 24h Completed). Live worker cards grouped by node with media type, title, source file, `720p H.264 / AAC MP4` badge, fps/speed/bitrate/elapsed/ETA, progress, Cancel (`/api/workers/{id}/cancel`) and FFmpeg log drawer. Live activity ticker (`activity-item`).
- **Wanted & Seerr Requests (`/ui/tab/wanted`):** filter chips, sort, bulk actions (Search Selected, Mark Fulfilled, Reset Failed); dense table with type, title/year (opens drawer), season/episode, air date (`Unreleased` flag), status + retry count, next search; row actions: Auto Search (`/api/wanted/{id}/search`), Interactive Release Picker modal (`/ui/modal/releases/{id}`) with go-ptn attributes, size, age, rejection reasons and one-click Grab (`/api/wanted/{id}/grab`), Lock/Mark Fulfilled (`/api/wanted/{id}/fulfill`).
- **Queue (`/ui/tab/queue`):** SABnzbd active downloads (`queue-update`) with category/indexer/size/remaining/progress/ETA and Cancel & Blacklist GUID (`/api/queue/sab/{nzo_id}/blacklist`); transcode/move pipeline with node, staging→destination, stage (`Queued → Encoding → FFprobe Verify → Atomic Move → Jellyfin Sync`), priority, retry/purge.
- **History & Storage Analytics (`/ui/tab/history`):** filter tabs (All / Grabs / Transcodes & Moves / Failures & Blocklisted); event badge, title, source→dest, size delta and % saved, node + encode duration, sync pills (`FFprobe OK`, `Jellyfin OK`, `Seerr Available`), drawer inspect.
- **Settings & Connections (`/ui/tab/settings`):** sub-tabs Connections / Indexers & Filters / Transcode & Nodes / Paths & Naming. Connection URL/API key, rate-limit pacing (`1 req/sec` + 429 backoff), categories, inline Test buttons (`/api/test/{service}`) with pass/fail pills for Seerr, Prowlarr, SABnzbd, Jellyfin. go-ptn block/allow tags, preferred sources/codecs, max source size caps. Paths & naming templates.

### 5.3 Backend Additions
- `activity_log` table (kind, level, message, wanted_id, created_at) feeding the ticker/history; live in-memory `liveJobs` map (progress, fps, speed, bitrate, ETA, log tail, cancel func).
- SSE hub in `internal/web/sse.go` (per-client channels, 15s heartbeat, fragment renderer).
- FFmpeg progress via `-progress pipe:1 -nostats`, cancellation through `exec.CommandContext`.
- Remote workers stream progress heartbeats to `/api/internal/jobs/{id}/progress`; cancellation fans out to `/api/worker/jobs/{id}/cancel`.

---

## 6. First-Run Setup Wizard (`/setup`)

A guided, 9-step onboarding flow gates the dashboard until `setup_complete` is
set (existing installs with all three integration keys are auto-detected and
skipped). Each step persists immediately through `POST /api/config`, so a
refresh never loses progress.

1. **Welcome** — FFmpeg/FFprobe detection, library summary, copyable Seerr webhook URL (`/webhook/seerr`, optional `?token=`).
2. **Seerr** — URL, API key, poll interval, webhook token, unsaved-value Test button.
3. **Prowlarr** — URL, API key, Test.
4. **SABnzbd** — URL, API key, movie/TV categories, completed-download staging folder, Test.
5. **Jellyfin** — URL, token, Seerr scan job, Test.
6. **Libraries** — add/remove root folders (`name`, `media_type`, `path`, `default`), per-path write check (`/api/setup/path-test`). The default root of each media type is used by `computeDest`.
7. **Encoding profile** — codec (H.264/H.265), target height, CRF, preset, audio bitrate/channels, volume boost (+ limiter), workers, FFmpeg paths, `/api/setup/ffmpeg` encoder detection (libx264/libx265/aac).
8. **Renaming & structure** — movie/TV templates with clickable token chips and a live preview (`/api/naming/preview`) that renders the full library path and warns about missing/colliding tokens.
9. **Finish** — required-component checklist and `POST /api/setup/finish`.

Config additions: `libraries []Library`, `setup_complete`, `video_codec`,
`audio_channels`. `validateConfig` clamps numeric ranges, normalises URLs,
guarantees one default library per media type and keeps legacy
`movies_dir`/`tv_dir` in sync for older configs.
