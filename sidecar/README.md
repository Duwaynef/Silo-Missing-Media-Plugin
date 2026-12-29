# Silo Missing Media – CLIP sidecar

A small CPU-only service that scores how well video frames match an episode title. It uses the int8 ONNX build of CLIP ViT-B/32 through `onnxruntime`. There is no PyTorch and no GPU. Models (about 150 MB) download on first start into `/models`.

The plugin works without it. Set it up only if you want frames ranked by what the episode is about.

## Unraid

1. Create the model folder: `mkdir -p /mnt/cache/appdata/silo-clip-models`
2. Run it with Compose, from this folder: `docker compose up -d`.
   Or in the Unraid Docker tab, add a container with repository `ghcr.io/duwaynef/silo-missing-media-clip:latest`, port `8099`, and path `/models` mapped to `/mnt/cache/appdata/silo-clip-models`.
3. Wait for the first model download, then check `http://<unraid-ip>:8099/health`. It should show `"ready": true`.
4. In Silo open the plugin settings, group **Episode thumbnails**, and set **CLIP sidecar URL** to `http://<unraid-ip>:8099/rank`.

## API

- `GET /health` returns `{"ok": true, "ready": bool, "model": "...", "error": null}`
- `POST /rank` takes `{"query": "...", "images": ["<base64 or data URL>", ...]}` and returns `{"query", "scores", "ranked_indices"}`

## Settings (environment variables)

| Variable | Default | Meaning |
| --- | --- | --- |
| `MODEL_DIR` | `/models` | Model cache folder |
| `PROMPT_PREFIX` | `a TV show frame showing ` | Prepended to the query |
| `MAX_IMAGES` | `64` | Maximum images per request |
| `ORT_THREADS` | `0` (auto) | onnxruntime CPU threads |

## Build locally

`docker build -t silo-missing-media-clip sidecar/`
