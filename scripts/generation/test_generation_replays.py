"""Portable tests of the native and independent replay protocols."""

from contextlib import redirect_stdout
import hashlib
import io
import json
from pathlib import Path
import struct
import sys
import tempfile
from types import SimpleNamespace
from unittest.mock import MagicMock, patch

import numpy as np

from test_generation_coverage import MLXFixture


class ReplyReplayTests(MLXFixture):
    def setUp(self):
        super().setUp()
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.output = self.root / "results.jsonl"
        self.fixture = self.root / "prompt.json"
        self.fixture.write_text(json.dumps(dict(prompt_tokens=[2, 3, 4], checkpoint_tokens=2,
                                                output_contract=dict(allowed_tools=["read"]))))
        settings = dict(temperature=1, top_k=4, top_p=.95, eos_token_id=[1])
        (self.root / "generation_config.json").write_text(json.dumps(settings))
        self.core.float32 = np.float32
        self.core.set_memory_limit = self.core.set_wired_limit = self.core.clear_cache = MagicMock()
        self.core.get_peak_memory = lambda: 100
        tokenizer = SimpleNamespace(decode=lambda tokens, **_: " ".join(map(str, tokens)))
        self.model = MagicMock(side_effect=self.predict)
        self.cache_states = []
        modules = {
            "tokenizers": SimpleNamespace(Tokenizer=SimpleNamespace(from_file=lambda _: tokenizer)),
            "mlx_lm.models.cache": SimpleNamespace(make_prompt_cache=lambda _: [SimpleNamespace(state=[])]),
            "mlx_lm.utils": SimpleNamespace(load_model=lambda *a, **kw: (self.model, None)),
        }
        self.enter_patch(patch.dict(sys.modules, modules))
        self.native = self.load("native_reply")
        self.logits = self.load("reference_logits")
        self.reference = self.load("reference_reply")

    def enter_patch(self, context):
        result = context.start()
        self.addCleanup(context.stop)
        return result

    def predict(self, tokens, cache):
        cache[0].state.extend(tokens[0].tolist())
        self.cache_states.append(tuple(cache[0].state))
        logits = np.zeros((1, 1, 8), dtype=np.float32)
        logits[0, 0, 1 if cache[0].state[-1] == 7 else 7] = 42
        return logits

    def cli(self, module, *args):
        with patch.object(sys, "argv", [module.__name__, *map(str, args)]), redirect_stdout(io.StringIO()) as output:
            module.main()
        return output.getvalue()

    def test_logit_rows_restore_identical_prefix_and_validate_boundary(self):
        summary = self.cli(self.logits, self.root, self.fixture, "--output", self.root,
                           "--memory-limit", 1024)
        self.assertEqual(self.cache_states, [(2, 3), (2, 3, 4), (2, 3, 4)])
        self.assertEqual([json.loads(row)["top"][0] for row in summary.splitlines()], [7, 7])
        rows = [np.fromfile(self.root / f"prompt.{mode}.f32", dtype="<f4") for mode in ("cold", "cached")]
        np.testing.assert_array_equal(rows[0], rows[1])
        self.assertEqual(rows[0][7], 42)
        with self.assertRaisesRegex(ValueError, "boundary"):
            self.logits.capture(self.model, dict(prompt_tokens=[2], checkpoint_tokens=1), self.root)

    def test_dotted_fixture_names_keep_full_stem_without_colliding(self):
        out = self.root / "dotted"
        out.mkdir()
        first = self.root / "run.a.json"
        second = self.root / "run.b.json"
        first.write_text(json.dumps(dict(prompt_tokens=[2, 3, 4], checkpoint_tokens=2)))
        second.write_text(json.dumps(dict(prompt_tokens=[2, 3, 7], checkpoint_tokens=2)))
        self.cli(self.logits, self.root, first, second, "--output", out, "--memory-limit", 1024)
        for name in ("run.a.cold.f32", "run.a.cached.f32", "run.b.cold.f32", "run.b.cached.f32"):
            self.assertTrue((out / name).is_file(), name)
        self.assertFalse((out / "run.cold.f32").exists())

    def test_duplicate_fixture_names_are_refused_before_loading_model(self):
        d1, d2, out = self.root / "d1", self.root / "d2", self.root / "dup-out"
        for d in (d1, d2, out):
            d.mkdir()
        f1, f2 = d1 / "run.a.json", d2 / "run.a.json"
        f1.write_text(json.dumps(dict(prompt_tokens=[2, 3, 4], checkpoint_tokens=2)))
        f2.write_text(json.dumps(dict(prompt_tokens=[2, 3, 4], checkpoint_tokens=2)))
        loader = MagicMock(return_value=(self.model, None))
        with patch.object(self.logits, "load_model", loader):
            with self.assertRaisesRegex(ValueError, "duplicate"):
                self.cli(self.logits, self.root, f1, f2, "--output", out, "--memory-limit", 1024)
        loader.assert_not_called()

    def test_reference_sampler_frames_and_restored_cache_do_not_leak_between_seeds(self):
        sampler = self.root / "sampler"
        sampler.write_text(f"#!{sys.executable}\n" + """
import json, struct, sys
def read_frame():
    header = sys.stdin.buffer.read(4)
    return sys.stdin.buffer.read(struct.unpack("<I", header)[0]) if header else b""
params = json.loads(read_frame())
assert params["seed"] in (1, 2) and params["eos"] == [1]
assert params["contract"]["allowed_tools"] == ["read"]
while True:
    frame = read_frame()
    if not frame:
        break
    row = struct.unpack("<8f", frame)
    token = row.index(max(row))
    sys.stdout.buffer.write(struct.pack("<II", 4, token))
    sys.stdout.buffer.flush()
""")
        sampler.chmod(0o700)
        self.cli(self.reference, self.root, self.fixture, "--seeds", 1, 2, "--sampler", sampler,
                 "--output", self.output, "--memory-limit", 1024)
        rows = [json.loads(line) for line in self.output.read_text().splitlines()]
        self.assertEqual({(r["mode"], r["masked"], r["seed"]) for r in rows},
                         {(m, mask, s) for m in ("cold", "cached") for mask in (True, False) for s in (1, 2)})
        self.assertEqual(len(rows), 8)
        self.assertTrue(all(r["stop"] == "eos" and r["tokens"] == [7, 1] for r in rows))
        self.assertEqual(self.cache_states.count((2, 3, 4, 7)), 8)

    def test_native_replay_reserves_allowance_and_distinguishes_diagnostic_cancellation(self):
        events = []
        reuse = 0
        sampled = 0
        allow_thought = False

        def rpc(method, **fields):
            nonlocal reuse, sampled, allow_thought
            events.append((method, fields))
            if method == "inspect":
                return {"plan": {"device_reservation_bytes": 128, "host_reservation_bytes": 64}}
            if method == "clear_prefix":
                reuse = 0
            if method == "begin":
                self.assertEqual(fields["request"]["max_new_tokens"], 16384)
                sampled = 0
                allow_thought = fields["request"]["output_contract"]["allow_thought"]
                prior, reuse = reuse, 2
                return {"reused_prefix_tokens": prior}
            if method == "advance":
                sampled += 1
                stop = "eos" if sampled == 2 and allow_thought else None
                return {"progress": {"token": None if stop else 7, "stop_reason": stop}}

        process = MagicMock()
        process.wait.return_value = 0
        client = SimpleNamespace(call=rpc)
        with patch.object(self.native.subprocess, "Popen", return_value=process), patch.object(self.native, "Client", return_value=client):
            self.cli(self.native, "runner", self.root, self.fixture, "--metallib", "kernel", "--artifact-id", "signed",
                     "--seeds", 1, "--output", self.output)
        rows = [json.loads(line) for line in self.output.read_text().splitlines()]
        self.assertEqual([r["reused_prefix_tokens"] for r in rows], [0, 2, 0, 2])
        self.assertEqual([r["stop"] for r in rows], ["harness_periodic_tail"] * 2 + ["eos"] * 2)
        self.assertEqual([len(r["tokens"]) for r in rows], [64, 64, 1, 1])
        self.assertEqual(rows[-1]["token_sha256"], hashlib.sha256(struct.pack("<I", 7)).hexdigest())
        self.assertIn(("inspect", dict(context_tokens=16387, prefill_chunk=128)), events)
        self.assertEqual([name for name, _ in events].count("cancel"), 2)
        self.assertEqual([name for name, _ in events[-2:]], ["unload", "shutdown"])
