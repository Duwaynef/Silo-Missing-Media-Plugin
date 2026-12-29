"""CPU-only CLIP ranking sidecar for Silo Missing Media.

Uses the int8-quantized ONNX export of CLIP ViT-B/32 (Xenova/clip-vit-base-patch32)
with onnxruntime: no PyTorch, no CUDA.

POST /rank {"query": "...", "images": ["<base64 or data URL>", ...]}
  -> {"query": ..., "scores": [...], "ranked_indices": [...]}
GET /health -> {"ok": true, "ready": bool, "model": ..., "error": ...}
"""
import base64
import io
import os
import threading
import time
from contextlib import asynccontextmanager

import numpy as np
from fastapi import FastAPI, HTTPException
from fastapi.responses import JSONResponse
from huggingface_hub import hf_hub_download
from PIL import Image
from pydantic import BaseModel
from tokenizers import Tokenizer

import onnxruntime as ort

MODEL_ID = os.environ.get("MODEL_ID", "Xenova/clip-vit-base-patch32")
MODEL_DIR = os.environ.get("MODEL_DIR", "/models")
PROMPT_PREFIX = os.environ.get("PROMPT_PREFIX", "a TV show frame showing ")
MAX_IMAGES = int(os.environ.get("MAX_IMAGES", "64"))
CONTEXT_LEN = 77
SIZE = 224
MEAN = np.array([0.48145466, 0.4578275, 0.40821073], dtype=np.float32)
STD = np.array([0.26862954, 0.26130258, 0.27577711], dtype=np.float32)

FILES = {
    "vision": "onnx/vision_model_quantized.onnx",
    "text": "onnx/text_model_quantized.onnx",
    "tokenizer": "tokenizer.json",
}


class State:
    ready = False
    error = None
    vision = None
    text = None
    tokenizer = None
    pad_id = 49407
    bos_id = 49406
    eos_id = 49407
    lock = threading.Lock()


def token_id(tok, text: str, fallback: int) -> int:
    """Look up a special token id without Tokenizer.token_to_id (missing in some versions)."""
    try:
        value = tok.get_vocab().get(text)
    except Exception:  # noqa: BLE001
        value = None
    return int(value) if value is not None else fallback


def load_models_once():
    try:
        os.makedirs(MODEL_DIR, exist_ok=True)
        paths = {
            key: hf_hub_download(MODEL_ID, filename, cache_dir=MODEL_DIR)
            for key, filename in FILES.items()
        }
        opts = ort.SessionOptions()
        opts.intra_op_num_threads = int(os.environ.get("ORT_THREADS", "0"))
        providers = ["CPUExecutionProvider"]
        State.vision = ort.InferenceSession(paths["vision"], opts, providers=providers)
        State.text = ort.InferenceSession(paths["text"], opts, providers=providers)
        tok = Tokenizer.from_file(paths["tokenizer"])
        State.bos_id = token_id(tok, "<|startoftext|>", 49406)
        State.eos_id = token_id(tok, "<|endoftext|>", 49407)
        State.pad_id = State.eos_id
        State.tokenizer = tok
        State.ready = True
        State.error = None
        return True
    except Exception as exc:  # noqa: BLE001 - surfaced through /health
        State.error = f"{type(exc).__name__}: {exc}"
        return False


def load_models(max_delay: float = 300.0, sleep=time.sleep):
    """Load the models, retrying with exponential backoff until they load."""
    delay = 5.0
    while not load_models_once():
        sleep(delay)
        delay = min(delay * 2, max_delay)


@asynccontextmanager
async def lifespan(_app):
    # Load in a thread so /health answers (ready=false) while models download.
    threading.Thread(target=load_models, daemon=True).start()
    yield


app = FastAPI(title="silo-missing-media-clip", lifespan=lifespan)


class RankRequest(BaseModel):
    query: str
    images: list[str]
    prefer_animation: bool = False


STYLE_POS = "a 2D animated cartoon frame"
STYLE_NEG = "a real-life live-action photograph of real people"
_style_vec = None


def style_vector() -> np.ndarray:
    """pos_emb - neg_emb for the cartoon-vs-live-action probe (computed once)."""
    global _style_vec
    if _style_vec is None:
        pos = l2(embed_text(STYLE_POS)).reshape(-1)
        neg = l2(embed_text(STYLE_NEG)).reshape(-1)
        _style_vec = pos - neg
    return _style_vec


def order_indices(scores, is_animated=None):
    """Indices best first. With is_animated, animated frames come before
    live-action ones and each group is sorted by score descending."""
    if is_animated is None:
        return sorted(range(len(scores)), key=lambda i: -scores[i])
    return sorted(range(len(scores)), key=lambda i: (not is_animated[i], -scores[i]))


def preprocess(b64: str) -> np.ndarray:
    if b64.startswith("data:"):
        b64 = b64.split(",", 1)[-1]
    img = Image.open(io.BytesIO(base64.b64decode(b64))).convert("RGB")
    w, h = img.size
    scale = SIZE / min(w, h)
    img = img.resize((max(SIZE, round(w * scale)), max(SIZE, round(h * scale))), getattr(Image, "Resampling", Image).BICUBIC)
    w, h = img.size
    left, top = (w - SIZE) // 2, (h - SIZE) // 2
    img = img.crop((left, top, left + SIZE, top + SIZE))
    arr = (np.asarray(img, dtype=np.float32) / 255.0 - MEAN) / STD
    return arr.transpose(2, 0, 1)


def l2(x: np.ndarray) -> np.ndarray:
    return x / np.clip(np.linalg.norm(x, axis=-1, keepdims=True), 1e-12, None)


def build_ids(ids, bos_id: int, eos_id: int, pad_id: int, length: int = CONTEXT_LEN):
    """Pure-Python BOS/EOS wrapping, truncation and padding. Returns (ids, real_len).

    Drops any BOS/EOS the tokenizer already added, then emits
    [BOS] + body[:length-2] + [EOS] + padding, so EOS always survives truncation.
    """
    body = [i for i in ids if i not in (bos_id, eos_id)][: length - 2]
    out = [bos_id] + body + [eos_id]
    n = len(out)
    return out + [pad_id] * (length - n), n


def embed_text(text: str) -> np.ndarray:
    enc = State.tokenizer.encode(text)
    ids, n = build_ids(list(enc.ids), State.bos_id, State.eos_id, State.pad_id)
    arr = np.array([ids], dtype=np.int64)
    inputs = {i.name: arr for i in State.text.get_inputs()}
    if "attention_mask" in inputs:
        inputs["attention_mask"] = (np.arange(CONTEXT_LEN)[None, :] < n).astype(np.int64)
    return pick_embedding(State.text, State.text.run(None, inputs), "text_embeds")


def pick_embedding(session, outputs, preferred: str) -> np.ndarray:
    names = [o.name for o in session.get_outputs()]
    if preferred in names:
        return outputs[names.index(preferred)]
    for name, out in zip(names, outputs):
        if "embed" in name:
            return out
    return outputs[0]


def embed_images(images: list[str]) -> np.ndarray:
    batch = np.stack([preprocess(i) for i in images]).astype(np.float32)
    inputs = {State.vision.get_inputs()[0].name: batch}
    return pick_embedding(State.vision, State.vision.run(None, inputs), "image_embeds")


@app.get("/health")
def health():
    body = {"ok": State.error is None, "ready": State.ready, "model": MODEL_ID, "error": State.error}
    if State.error is not None and not State.ready:
        return JSONResponse(status_code=503, content=body)
    return body


@app.post("/rank")
def rank(req: RankRequest):
    if not State.ready:
        raise HTTPException(status_code=503, detail=State.error or "models are still loading")
    if not req.images:
        raise HTTPException(status_code=400, detail="images must not be empty")
    if len(req.images) > MAX_IMAGES:
        raise HTTPException(status_code=400, detail=f"at most {MAX_IMAGES} images per request")
    query = req.query.strip()
    if not query:
        raise HTTPException(status_code=400, detail="query must not be empty")
    try:
        with State.lock:
            img_emb = l2(embed_images(req.images))
            txt_emb = l2(embed_text(PROMPT_PREFIX + query))
    except HTTPException:
        raise
    except Exception as exc:  # noqa: BLE001
        raise HTTPException(status_code=400, detail=f"could not process request: {exc}") from exc
    scores = (img_emb @ txt_emb.reshape(-1)).astype(float)
    out = {"query": query, "scores": scores.tolist()}
    if req.prefer_animation:
        # Same image embeddings as above: no extra vision pass.
        with State.lock:
            vec = style_vector()
        style = (img_emb @ vec).astype(float).tolist()
        animated = [s >= 0.0 for s in style]
        out["style_scores"] = style
        out["is_animated"] = animated
        out["ranked_indices"] = order_indices(scores.tolist(), animated)
    else:
        out["ranked_indices"] = order_indices(scores.tolist())
    return out
