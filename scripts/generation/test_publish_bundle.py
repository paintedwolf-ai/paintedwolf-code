"""Contracts for uploading signed student bundles."""

import hashlib

import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import publish_bundle


def signed(model, device, revision="r1", digest="a" * 64):
    payload = "model.safetensors" if device == "mlx" else "model.gguf"
    files = [{"name": "config.json"}, {"name": "chat_template.jinja"}] if device == "mlx" else []
    return {"manifest": {"model": model, "revision": revision, "device": device,
                         "artifact": {"name": payload, "digest": digest}, "files": files},
            "signature": "s", "key_id": "k"}


def write_bundle_and_probe(root, manifest):
    bundle = root / "bundle"
    bundle.mkdir(exist_ok=True)
    raw = json.dumps(manifest).encode()
    (bundle / "manifest.json").write_bytes(raw)
    inner = manifest["manifest"]
    receipt = {
        "schema": "pw-load-probe/1",
        "passed": True,
        "failure": None,
        "model": inner["model"],
        "bundle": inner["device"],
        "revision": inner["revision"],
        "manifest_sha256": hashlib.sha256(raw).hexdigest(),
        "artifact_sha256": inner["artifact"]["digest"],
    }
    probe = root / "probe.json"
    probe.write_text(json.dumps(receipt))
    return bundle, probe


class Recorder:
    """Stands in for model-bundle and the immutable put."""

    def __init__(self, answer, refuse=None):
        self.answer, self.refuse, self.calls = answer, refuse, []

    def __call__(self, args, check=False, **kw):
        self.calls.append(args)
        if args[0] == "bash" and self.refuse and args[args.index("--key") + 1].endswith(self.refuse):
            raise subprocess.CalledProcessError(1, args)
        return subprocess.CompletedProcess(args, 0, json.dumps(self.answer) if args[0] != "bash" else "", "")


class PublishTests(unittest.TestCase):
    def test_every_student_and_device_uploads_payloads_then_the_manifest(self):
        for model in publish_bundle.MODELS:
            for device in publish_bundle.DEVICES:
                with self.subTest(model=model, device=device), tempfile.TemporaryDirectory() as directory:
                    manifest = signed(model, device)
                    bundle, probe = write_bundle_and_probe(Path(directory), manifest)
                    run = Recorder(manifest)
                    keys = publish_bundle.publish("/bin/model-bundle", bundle, "/keys.json", model, device,
                                                  load_probe=probe, run=run)
                    prefix = "models/%s/%s/r1/" % (model, device)
                    self.assertTrue(all(key.startswith(prefix) for key in keys))
                    self.assertEqual(keys[-1], prefix + "manifest.json")
                    self.assertEqual(run.calls[0][:3], ["/bin/model-bundle", "-bundle", str(bundle)])
                    puts = [call for call in run.calls if call[0] == "bash"]
                    self.assertEqual([call[call.index("--key") + 1] for call in puts], keys)
                    types = {call[call.index("--key") + 1]: call[call.index("--content-type") + 1] for call in puts}
                    self.assertEqual(types[prefix + "manifest.json"], "application/json")

    def test_a_bundle_for_another_slot_or_an_unknown_student_is_refused(self):
        run = Recorder(signed("gemma4-12b-paintedwolf", "mlx"))
        with self.assertRaisesRegex(ValueError, "another model or device"):
            publish_bundle.publish("/bin/model-bundle", "/bundle", "/keys.json", "gemma4-e4b-paintedwolf", "mlx", run=run)
        self.assertFalse([call for call in run.calls if call[0] == "bash"])
        with self.assertRaisesRegex(ValueError, "a student bundle is one of"):
            publish_bundle.publish("/bin/model-bundle", "/bundle", "/keys.json", "gemma4-e4b-paintedwolf", "cuda", run=run)

    def test_an_unverified_bundle_uploads_nothing(self):
        def refuse(args, **kw):
            raise subprocess.CalledProcessError(1, args)
        with self.assertRaises(subprocess.CalledProcessError):
            publish_bundle.publish("/bin/model-bundle", "/bundle", "/keys.json", "gemma4-e4b-paintedwolf", "vulkan", run=refuse)

    def test_a_refused_payload_leaves_the_manifest_unpublished(self):
        with tempfile.TemporaryDirectory() as directory:
            manifest = signed("gemma4-26b-paintedwolf", "mlx")
            bundle, probe = write_bundle_and_probe(Path(directory), manifest)
            run = Recorder(manifest, refuse="config.json")
            with self.assertRaises(subprocess.CalledProcessError):
                publish_bundle.publish("/bin/model-bundle", bundle, "/keys.json", "gemma4-26b-paintedwolf", "mlx",
                                       load_probe=probe, run=run)
            keys = [call[call.index("--key") + 1] for call in run.calls if call[0] == "bash"]
            self.assertFalse(any(key.endswith("manifest.json") for key in keys))

    def test_a_real_verifier_and_put_script_run_end_to_end(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            manifest = signed("gemma4-e4b-paintedwolf", "vulkan")
            bundle, probe = write_bundle_and_probe(root, manifest)
            fake = root / "model-bundle"
            fake.write_text("#!/bin/sh\necho '%s'\n" % json.dumps(manifest))
            fake.chmod(0o755)
            log = root / "puts.log"
            put = root / "put.sh"
            put.write_text('#!/bin/sh\necho "$2" >> %s\n' % log)
            keys = publish_bundle.publish(fake, bundle, "/keys.json", "gemma4-e4b-paintedwolf", "vulkan",
                                          load_probe=probe, put=put)
            self.assertEqual(log.read_text().split(), keys)
            self.assertEqual(keys, ["models/gemma4-e4b-paintedwolf/vulkan/r1/model.gguf",
                                    "models/gemma4-e4b-paintedwolf/vulkan/r1/manifest.json"])

    def test_release_pin_binds_manifest_bytes_and_all_payload_sizes(self):
        manifest = signed(publish_bundle.MODELS[1], "mlx")
        manifest["manifest"]["artifact"]["bytes"] = 4
        for entry in manifest["manifest"]["files"]:
            entry["bytes"] = 3
        with tempfile.TemporaryDirectory() as directory:
            bundle = Path(directory)
            raw = json.dumps(manifest, indent=2).encode()
            (bundle / "manifest.json").write_bytes(raw)
            pin = publish_bundle.release_pin(bundle, manifest)
            self.assertEqual(pin["ManifestSHA256"], hashlib.sha256(raw).hexdigest())
            self.assertEqual(pin["TotalBytes"], 4 + 3 * len(manifest["manifest"]["files"]))
            (bundle / "manifest.json").write_text("{}")
            with self.assertRaisesRegex(ValueError, "changed"):
                publish_bundle.release_pin(bundle, manifest)

    def test_the_command_line_prints_each_key(self):
        calls = []
        argv = ["publish_bundle.py", "--model-bundle", "/bin/mb", "--bundle", "/b", "--authority", "/k.json",
                "--model", "gemma4-12b-paintedwolf", "--device", "mlx", "--load-probe", "/probe.json"]
        with patch.object(sys, "argv", argv), patch.object(publish_bundle, "publish", lambda *a: calls.append(a) or ["k1", "k2"]), \
                patch("sys.stdout", new_callable=io.StringIO) as out:
            publish_bundle.main()
        self.assertEqual(out.getvalue().split(), ["k1", "k2"])
        self.assertEqual(calls[0][3:], ("gemma4-12b-paintedwolf", "mlx", Path("/probe.json")))

    def test_publish_requires_matching_passing_load_probe_receipt_before_first_upload(self):
        model, device = "gemma4-e4b-paintedwolf", "mlx"
        manifest = signed(model, device)
        manifest["manifest"]["artifact"]["digest"] = "a" * 64
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            bundle = root / "bundle"
            bundle.mkdir()
            raw = json.dumps(manifest).encode()
            (bundle / "manifest.json").write_bytes(raw)
            valid_receipt = {
                "schema": "pw-load-probe/1",
                "passed": True,
                "failure": None,
                "model": model,
                "bundle": device,
                "revision": "r1",
                "manifest_sha256": hashlib.sha256(raw).hexdigest(),
                "artifact_sha256": "a" * 64,
            }
            receipt_path = root / "probe.json"
            for mutation in (
                {"schema": "other/1"},
                {"passed": False},
                {"failure": {"code": "load_failed", "detail": "boom"}},
                {"model": "gemma4-12b-paintedwolf"},
                {"bundle": "vulkan"},
                {"revision": "r2"},
                {"manifest_sha256": "0" * 64},
                {"artifact_sha256": "f" * 64},
            ):
                with self.subTest(mutation=mutation):
                    bad = dict(valid_receipt, **mutation)
                    receipt_path.write_text(json.dumps(bad))
                    run = Recorder(manifest)
                    with self.assertRaises(ValueError):
                        publish_bundle.publish("/bin/model-bundle", bundle, "/keys.json", model, device,
                                               load_probe=receipt_path, run=run)
                    self.assertFalse([call for call in run.calls if call[0] == "bash"])
            run = Recorder(manifest)
            with self.assertRaisesRegex(ValueError, "pw-load-probe/1"):
                publish_bundle.publish("/bin/model-bundle", bundle, "/keys.json", model, device, run=run)
            self.assertFalse([call for call in run.calls if call[0] == "bash"])

    def test_cli_requires_load_probe_for_upload_but_not_for_print_pin(self):
        base = ["publish_bundle.py", "--model-bundle", "/bin/mb", "--bundle", "/b", "--authority", "/k.json",
                "--model", "gemma4-12b-paintedwolf", "--device", "mlx"]
        with patch.object(sys, "argv", base), patch.object(publish_bundle, "publish") as upload, \
                patch("sys.stderr", new_callable=io.StringIO):
            with self.assertRaises(SystemExit) as raised:
                publish_bundle.main()
            self.assertNotEqual(raised.exception.code, 0)
            upload.assert_not_called()

        manifest = signed("gemma4-12b-paintedwolf", "mlx")
        manifest["manifest"]["artifact"]["bytes"] = 4
        for entry in manifest["manifest"]["files"]:
            entry["bytes"] = 3
        with tempfile.TemporaryDirectory() as directory:
            bundle = Path(directory)
            (bundle / "manifest.json").write_text(json.dumps(manifest))
            pin_argv = ["publish_bundle.py", "--model-bundle", "/bin/mb", "--bundle", str(bundle),
                        "--authority", "/k.json", "--model", "gemma4-12b-paintedwolf", "--device", "mlx", "--print-pin"]
            with patch.object(sys, "argv", pin_argv), patch.object(publish_bundle, "verified", return_value=manifest), \
                    patch("sys.stdout", new_callable=io.StringIO) as out:
                publish_bundle.main()
            self.assertEqual(json.loads(out.getvalue())["Revision"], "r1")

if __name__ == "__main__":
    unittest.main()
