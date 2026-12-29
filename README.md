# Silo Missing Media

A [Silo](https://github.com/Silo-Server/silo-server) plugin that fills **missing TV episode stills**. Since **v0.4.0** it talks to Silo's `/api/v2` API directly: it asks Silo which episodes have no episode still, extracts a quality-checked frame with `ffmpeg`, and **uploads it to Silo** as the still. **No `-thumb.jpg` sidecar files are written to your media folders**, so `/mnt/user/data` can stay mounted read-only (`ro`).

- Plugin ID: `community.silo-missing-media`
- Task: `fill-missing-episode-thumbs` (`scheduled_task.v1`, default: daily at 04:00)
- Platforms: `linux/amd64`, `linux/arm64`

## How it works (v0.4.0)

1. In Silo create an **admin API key** and paste it into the plugin's **Silo API → API key** setting (and set **Silo API origin**, default `http://localhost:8080`).
2. The task lists your TV libraries (`GET /api/v2/libraries`), their series (`GET /api/v2/catalog?type=series`), seasons and episodes (`GET /api/v2/catalog/series/{id}/seasons[/{num}/episodes]`).
3. An episode counts as *having a still* only when Silo reports a `still_url` that is a real episode still (`still_is_episode_still` is not `false`). Series artwork used as a fallback counts as missing.
4. For each missing episode it asks Silo for the file path (`GET /api/v2/admin/items/{id}/files`), picks the best frame (quality filter and optional CLIP ranking, using the real show and episode title) and uploads it with `POST /api/v2/admin/items/{id}/images/upload` (`type=still`).
5. It logs a summary (libraries, episodes checked, already had a still, uploaded, failed) and stops cleanly when Silo cancels the task.

The plugin still needs to **read** the episode files at the paths Silo reports (read-only is fine). Nothing is ever written next to the media.

## FFmpeg

ffmpeg is **not** bundled in the plugin. Lookup order (ffmpeg and ffprobe separately):

1. `ffmpeg_path` / `ffprobe_path` setting
2. `/opt/silo-ffmpeg/bin/ffmpeg`, `/opt/silo-ffmpeg/bin/ffprobe` (Silo's Docker image)
3. `/usr/lib/jellyfin-ffmpeg/bin/{ffmpeg,ffprobe}`
4. `/usr/lib/jellyfin-ffmpeg/{ffmpeg,ffprobe}`
5. `PATH`

## Unraid / Docker

Mount your media into Silo's container **read-only** (`ro`); the plugin never writes there. The plugin reaches Silo's API at **Silo API origin** (the default `http://localhost:8080` works when the plugin runs inside the Silo container).

## Quick Install (Custom Repository)

In Silo go to **Admin → Integrations → Plugins → Repositories** and add this repository URL:

```
https://raw.githubusercontent.com/Duwaynef/Silo-Missing-Media-Plugin/main/index.json
```

Prefer the always-latest release asset? This URL works too:

```
https://github.com/Duwaynef/Silo-Missing-Media-Plugin/releases/latest/download/index.json
```

The plugin then appears in the plugin list and can be installed from there. `index.json` is updated automatically on every release.

## Missing Media picker (admin UI)

After installing, open **Missing Media** in Silo's admin navigation. The list comes from Silo's API and shows `SxxExx · Title` with the show underneath and a **Missing** / **Has still** badge; **Missing stills only** is ticked by default. Search by show, episode title or `S01E02`. Click an episode and pick a **3×3 / 4×4 / 5×5** grid of random frames: they appear one by one as ffmpeg finishes each, so even slow disks never hit Silo's 10-second proxy limit. Click a frame to upload it to Silo as the still. **New random set** re-rolls, **Refresh** re-reads Silo (the list is cached for 2 minutes and a large library loads in the background with a progress note).

## Smarter frame choice

- **Quality filter** (on by default): candidate frames are scored in pure Go and dark, near-white, flat-color and blurry/transition frames are skipped. The scheduled task tests 6 candidates per episode and never skips an episode just because every frame looks dark. The picker lists the best-looking frames first.
- **CLIP ranking** (optional): run the CPU-only [`sidecar/`](sidecar/README.md) container (`ghcr.io/duwaynef/silo-missing-media-clip`) and set **CLIP sidecar URL** (for example `http://192.168.1.100:8099/rank`). Frames are then ranked by how well they match the episode title; the picker shows a match score on each tile and the scheduled task tests **CLIP candidate frames** (default 18) per episode. If the sidecar is down, the plugin falls back to the quality score.

## Logs

Plugin logs go to Silo's container log: `docker logs Silo`, or on Unraid **Docker → Silo → Logs**.

## Installation (manual)

1. Download `plugin-linux-amd64` (or `-arm64`) and `checksums.txt` from the latest GitHub Release.
2. Install the plugin in Silo's admin plugin page using the binary matching your platform.
3. Open the plugin settings, set the **Silo API** group (API key, origin).
4. Try **Dry run** first, then run the task `Fill missing episode stills` from Silo's scheduled tasks (or wait for the schedule).

## Configuration

Settings group **Silo API** (`silo`):

| Option | Default | Notes |
| --- | --- | --- |
| `api_origin` | `http://localhost:8080` | Where the plugin reaches Silo |
| `api_key` | empty | Admin API key created in Silo (secret, required) |
| `library_filter` | empty | Comma-separated library names or IDs; empty = all TV libraries |

Settings group **Episode thumbnails** (`thumbnails`):

| Option | Default | Notes |
| --- | --- | --- |
| `min_percent` | `20` | 1–95 |
| `max_percent` | `75` | 5–99 (raised to `min_percent` if lower) |
| `quality_filter` | `true` | Skip dark, flat or blurry frames |
| `clip_endpoint` | empty | Optional CLIP sidecar URL |
| `clip_candidates` | `18` | 9–48 frames ranked per episode when CLIP is on |
| `ffmpeg_path` / `ffprobe_path` | empty | Optional overrides (auto-detected) |
| `max_per_run` | `0` | 0 = unlimited |
| `dry_run` | `false` | Log only; no ffmpeg run, nothing uploaded |

Settings group **Plugin logging** (`logging`): `level` = `debug|info|warn|error` (default `info`).

## Development

```sh
make test              # go test -race ./...
make vet
make build-all         # dist/plugin-linux-{amd64,arm64}
make checksums         # + dist/checksums.txt
./dist/plugin-linux-amd64 manifest
```

Releases: push a `v*` tag; the workflow builds both binaries, verifies the manifest and publishes a GitHub Release. Keep `manifest.json` `version` and `var version` in `main.go` in sync.

## License

AGPL-3.0-or-later.


## v0.5.0 additions

- **Cartoon filter (`prefer_animation`, default on):** for series whose genres include Animation, Anime or Cartoon, and with the CLIP sidecar configured, the scheduled task and the picker prefer cartoon frames over live-action ones (intro or credits shots). The picker dims live-action tiles with a "Live-action" tag. Requires the v0.5.0 sidecar image.
- **Update history:** every still the plugin uploads (auto or manual) is remembered in `history.json` (under `/config/plugins/community.silo-missing-media/` when `/config` is writable, otherwise the user config dir). The picker has **Missing / Updated by plugin / All** filters and shows `Auto · 07:53` / `Manual · 12:14` badges; click one to pick a better frame.
- Silo requests retry up to 4 times on HTTP 429/502/503/504 (honoring `Retry-After`).
