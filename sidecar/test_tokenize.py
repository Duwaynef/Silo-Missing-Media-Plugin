"""Smoke test: python3 -m unittest sidecar/test_tokenize.py (needs only the stdlib + numpy-free path)."""
import ast
import pathlib
import unittest

SRC = pathlib.Path(__file__).with_name("app.py").read_text()
FORBIDDEN = ("token_to_id", "enable_truncation", "enable_padding")


def load_build_ids():
    tree = ast.parse(SRC)
    fn = next(n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name == "build_ids")
    ns = {"CONTEXT_LEN": 77}
    exec(compile(ast.Module([fn], []), "app.py", "exec"), ns)
    return ns["build_ids"]


def load_order_indices():
    tree = ast.parse(SRC)
    fn = next(n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name == "order_indices")
    ns = {}
    exec(compile(ast.Module([fn], []), "app.py", "exec"), ns)
    return ns["order_indices"]


class TokenizeTest(unittest.TestCase):
    def test_no_version_specific_calls(self):
        for name in FORBIDDEN:
            self.assertNotIn(name + "(", SRC)

    def test_build_ids(self):
        f = load_build_ids()
        ids, n = f([1, 2, 3], 49406, 49407, 49407)
        self.assertEqual((len(ids), n, ids[:5]), (77, 5, [49406, 1, 2, 3, 49407]))
        ids, n = f([49406, 5, 49407], 49406, 49407, 49407)  # tokenizer already wrapped
        self.assertEqual((n, ids[:3]), (3, [49406, 5, 49407]))
        ids, n = f(list(range(500)), 49406, 49407, 49407)  # long: EOS kept at index 76
        self.assertEqual((len(ids), n, ids[0], ids[76]), (77, 77, 49406, 49407))

    def test_order_indices(self):
        f = load_order_indices()
        scores = [0.9, 0.5, 0.7, 0.1]
        self.assertEqual(f(scores), [0, 2, 1, 3])  # plain: by score
        self.assertEqual(f(scores, [False, True, False, True]), [1, 3, 0, 2])  # animated first


if __name__ == "__main__":
    unittest.main()
