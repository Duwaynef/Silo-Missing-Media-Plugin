"""End-to-end tokenizer smoke test, run during the Docker build.

Loads the real CLIP tokenizer.json and checks the exact calls app.py makes
(Tokenizer.from_file, get_vocab, encode) so an incompatible `tokenizers`
release fails the image build instead of failing at runtime.
"""
import tempfile

from huggingface_hub import hf_hub_download
from tokenizers import Tokenizer

import app


def main():
    with tempfile.TemporaryDirectory() as cache:
        path = hf_hub_download(app.MODEL_ID, app.FILES["tokenizer"], cache_dir=cache)
        tok = Tokenizer.from_file(path)
    assert hasattr(tok, "encode"), "tokenizers.Tokenizer has no encode(); pin tokenizers<1.0"
    bos = app.token_id(tok, "<|startoftext|>", -1)
    eos = app.token_id(tok, "<|endoftext|>", -1)
    assert (bos, eos) == (49406, 49407), (bos, eos)
    enc = tok.encode(app.PROMPT_PREFIX + "canoe")
    assert len(enc.ids) > 2, enc.ids
    ids, n = app.build_ids(list(tok.encode("a TV show frame showing canoe").ids), bos, eos, eos)
    assert len(ids) == app.CONTEXT_LEN == 77, len(ids)
    assert ids[0] == bos and ids[n - 1] == eos and n > 2, (n, ids[:12])
    assert app.order_indices([0.1, 0.9, 0.5], [True, False, True]) == [2, 0, 1]
    print("tokenizer smoke test ok:", len(enc.ids), "tokens, padded to", len(ids))


if __name__ == "__main__":
    main()
