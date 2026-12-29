# Silo Missing Media

A [Silo](https://github.com/Silo-Server/silo-server) scheduled-task plugin that fills **missing TV episode thumbnails**. For every episode video without a local thumbnail, it extracts a random frame from the middle of the episode with `ffmpeg` and saves it beside the video as `<episode basename>-thumb.jpg`. Silo reads that file natively when Local metadata / artwork is enabled.

- Plugin ID: `community.silo-missing-media`
- Task: `fill-missing-episode-thumbs` (`scheduled_task.v1`, default: daily at 04:00)
- Platforms: `linux/amd64`, `linux/arm64`

## How it works

1. Walks each configured media path (missing roots are skipped with a warning).
2. Skips hidden files/folders and `extras`, `featurettes`, `trailers`, `sample`, `.trickplay`, `@eaDir`, etc.
3. Considers `.mkv .mp4 .m4v .avi .mov .ts .webm .wmv`.
4. Skips an episode if `<base>-thumb.{jpg,jpeg,png,webp,tbn,gif}` or `<base>.{jpg,jpeg,png,webp,tbn,gif}` already exists (unless *Overwrite existing* is on).
5. Reads the duration with `ffprobe`, picks a random time between `min_percent` and `max_percent`, extracts one frame to a temp file in the same folder and renames it into place, so partial files are never left behind. If the duration is unreadable it falls back to 10 s.
6. Stops cleanly when Silo cancels the task.

## FFmpeg

ffmpeg is **not** bundled in the plugin. Lookup order (ffmpeg and ffprobe separately):

1. `ffmpeg_path` / `ffprobe_path` setting
2. `/opt/silo-ffmpeg/bin/ffmpeg`, `/opt/silo-ffmpeg/bin/ffprobe` (Silo's Docker image)
3. `/usr/lib/jellyfin-ffmpeg/bin/{ffmpeg,ffprobe}`
4. `/usr/lib/jellyfin-ffmpeg/{ffmpeg,ffprobe}`
5. `PATH`

## Unraid / Docker

The plugin writes next to your media, so Silo's container needs **write** access. If you mounted `/mnt/user/data` as `ro`, change it to `rw`. Set `media_paths` to the path *as seen inside the Silo container* (e.g. `/mnt/user/data/tv`).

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

After installing, open **Missing Media** in Silo's admin navigation. Search episodes, optionally tick **Missing thumbs only**, click an episode and pick a **3×3 / 4×4 / 5×5** grid of random frames. Click any frame to save it as `<episode>-thumb.jpg` (this also overrides an existing thumbnail). **New random set** re-rolls the frames and **Refresh** rescans your folders (the list is cached for 2 minutes). On slow disks a large grid may return only the frames that finished in time; click **New random set** for more.

## Smarter frame choice

- **Quality filter** (on by default): candidate frames are scored in pure Go and dark, near-white, flat-color and blurry/transition frames are skipped. The scheduled task tests 6 candidates per episode and never skips an episode just because every frame looks dark. The picker lists the best-looking frames first.
- **CLIP ranking** (optional): run the CPU-only [`sidecar/`](sidecar/README.md) container (`ghcr.io/duwaynef/silo-missing-media-clip`) and set **CLIP sidecar URL** (for example `http://192.168.1.100:8099/rank`). Frames are then ranked by how well they match the episode title; the picker shows a match score on each tile and the scheduled task tests **CLIP candidate frames** (default 18) per episode. If the sidecar is down, the plugin falls back to the quality score.

## Logs

Plugin logs go to Silo's container log: `docker logs Silo`, or on Unraid **Docker → Silo → Logs**.

## Provider priority

Generated thumbnails are a fallback. If you want official images to win automatically, set **Provider Priority** so **TVDB / TMDB** sit above **Local metadata**.

## Installation (manual)

1. Download `plugin-linux-amd64` (or `-arm64`) and `checksums.txt` from the latest GitHub Release.
2. Install the plugin in Silo's admin plugin page using the binary matching your platform.
3. Open the plugin settings, set **Media paths**, and enable Local metadata / artwork on the TV library.
4. Try **Dry run** first, then run the task `Fill missing episode thumbnails` from Silo's scheduled tasks (or wait for the schedule). Refresh the library afterwards so Silo picks up the new images.

## Configuration

Settings group **Episode thumbnails** (`thumbnails`):

| Option | Default | Notes |
| --- | --- | --- |
| `media_paths` | empty | Comma- or newline-separated root directories |
| `min_percent` | `20` | 1–95 |
| `max_percent` | `75` | 5–99 (raised to `min_percent` if lower) |
| `thumb_suffix` | `-thumb.jpg` | Appended to the episode base name |
| `ffmpeg_path` / `ffprobe_path` | empty | Optional overrides |
| `max_per_run` | `0` | 0 = unlimited |
| `dry_run` | `false` | Log only, write nothing |
| `overwrite_existing` | `false` | Regenerate even if a sidecar exists |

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
