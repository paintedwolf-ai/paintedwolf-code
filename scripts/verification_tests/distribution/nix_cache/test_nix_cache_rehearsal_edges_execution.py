"""Cache rehearsal rejects altered closure bytes and untrusted substitution."""

import base64
from contextlib import contextmanager
from io import StringIO
import json
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

from scripts.nix_cache import admission, rehearsal, rehearsal_transport
from scripts.release_assembly.refusal import RefusalError


OUTPUT = "/nix/store/" + "0" * 32 + "-application"
DEPENDENCY = "/nix/store/" + "1" * 32 + "-dependency"


class NixCacheRehearsalEdges(unittest.TestCase):
    def test_negative_cache_and_altered_closure_are_refused_before_success_report(self):
        with tempfile.TemporaryDirectory() as temporary:
            work = Path(temporary)
            cache = work / "cache"
            (cache / "nar").mkdir(parents=True)
            (cache / "nar/payload.nar.xz").write_bytes(b"signed NAR")
            (cache / ("0" * 32 + ".narinfo")).write_text("NarSize: 10\n")
            (cache / ("1" * 32 + ".narinfo")).write_text("NarSize: 9\n")
            keys = ["old-public", "new-public"]
            report = {"request": {"mode": "rehearsal", "system": "x86_64-linux"},
                      "closure": {OUTPUT: {"references": [DEPENDENCY]}, DEPENDENCY: {"references": []}},
                      "objects": [{"name": "nar/payload.nar.xz", "phase": "nar"}],
                      "nix_version": "nix 2.0"}
            selected = SimpleNamespace(work=work, system="x86_64-linux", source="local?root=source",
                                       output=OUTPUT, keys=keys, key_files=[work / "old", work / "new"],
                                       cache=cache, report=report)

            @contextmanager
            def fixture():
                yield selected

            def nix(*arguments, **_kwargs):
                if arguments[0] == "copy" and "--trusted-public-keys" in arguments:
                    if arguments[arguments.index("--trusted-public-keys") + 1] == keys[1]:
                        raise RefusalError("nix-untrusted-signature", "wrong cold-substitution key")
                return ""

            def verify(candidate, _outputs, public):
                if candidate == cache and public == [keys[1]]:
                    raise RefusalError("nix-untrusted-signature", "wrong cache signing key")
                if candidate == cache or candidate.name == "rotated":
                    return
                nar = candidate / "nar/payload.nar.xz"
                app = candidate / ("0" * 32 + ".narinfo")
                dependency = candidate / ("1" * 32 + ".narinfo")
                if not nar.exists() or not app.exists() or not dependency.exists():
                    raise RefusalError("nix-missing-object", "missing cache object")
                if nar.read_bytes() != b"signed NAR":
                    raise RefusalError("nix-corrupt-content", "changed cache closure")
                if app.read_text() != "NarSize: 10\n":
                    raise RefusalError("nix-untrusted-signature", "changed cache metadata")

            def validate_request(req, pol):
                if pol["mode"] != req["mode"]:
                    raise RefusalError("trust-policy-mode-mismatch", "production refused")
                raise RefusalError("rehearsal-key-in-production", "production refused")

            with patch.object(rehearsal, "cache_fixture", fixture), \
                 patch.object(rehearsal, "construct", side_effect=RefusalError("derivation-system-mismatch", "wrong system")), \
                 patch.object(rehearsal, "verify", side_effect=verify), \
                 patch.object(rehearsal, "nix", side_effect=nix), \
                 patch.object(rehearsal, "path_info", return_value=report["closure"]), \
                 patch.object(rehearsal, "local_store", side_effect=lambda root: "local?root=" + str(root)), \
                 patch.object(rehearsal, "inventory", return_value=report["objects"]), \
                 patch.object(rehearsal, "validate_request", side_effect=validate_request), \
                 patch.object(rehearsal_transport, "run", return_value=["ordinary-http"]), \
                 patch("sys.stdout", new_callable=StringIO) as output:
                rehearsal.main()
            result = json.loads(output.getvalue())
            self.assertEqual(result["status"], "passed")
            self.assertIn("altered-nar", result["checks"])
            self.assertIn("ordinary-http", result["checks"])

    def test_rehearsal_fails_when_wrong_key_check_raises_unrelated_value_error(self):
        with tempfile.TemporaryDirectory() as temporary:
            work = Path(temporary)
            cache = work / "cache"
            (cache / "nar").mkdir(parents=True)
            (cache / "nar/payload.nar.xz").write_bytes(b"signed NAR")
            (cache / ("0" * 32 + ".narinfo")).write_text("NarSize: 10\n")
            (cache / ("1" * 32 + ".narinfo")).write_text("NarSize: 9\n")
            keys = ["old-public", "new-public"]
            report = {"request": {"mode": "rehearsal", "system": "x86_64-linux"},
                      "closure": {OUTPUT: {"references": [DEPENDENCY]}, DEPENDENCY: {"references": []}},
                      "objects": [{"name": "nar/payload.nar.xz", "phase": "nar"}],
                      "nix_version": "nix 2.0"}
            selected = SimpleNamespace(work=work, system="x86_64-linux", source="local?root=source",
                                       output=OUTPUT, keys=keys, key_files=[work / "old", work / "new"],
                                       cache=cache, report=report)

            @contextmanager
            def fixture():
                yield selected

            def verify_with_disk_full(candidate, _outputs, public):
                if candidate == cache and public == [keys[1]]:
                    raise ValueError("disk full while running nix")
                if candidate == cache or candidate.name == "rotated":
                    return
                raise ValueError("unexpected failure")

            with patch.object(rehearsal, "cache_fixture", fixture), \
                 patch.object(rehearsal, "construct", side_effect=RefusalError("derivation-system-mismatch", "wrong system")), \
                 patch.object(rehearsal, "verify", side_effect=verify_with_disk_full), \
                 patch.object(rehearsal, "nix", return_value=""), \
                 patch.object(rehearsal, "path_info", return_value=report["closure"]), \
                 patch.object(rehearsal, "local_store", side_effect=lambda root: "local?root=" + str(root)), \
                 patch.object(rehearsal, "inventory", return_value=report["objects"]), \
                 patch.object(rehearsal, "validate_request", side_effect=ValueError("production refused")), \
                 patch.object(rehearsal_transport, "run", return_value=["ordinary-http"]):
                with self.assertRaisesRegex(ValueError, "disk full while running nix"):
                    rehearsal.main()

    def test_must_refuse_rejects_successful_invalid_operation(self):
        with self.assertRaisesRegex(ValueError, "accepted unexpected success"):
            rehearsal.must_refuse(lambda: None, "unexpected success", expected="nix-untrusted-signature")
        with self.assertRaisesRegex(ValueError, "unrelated value error"):
            rehearsal.must_refuse(
                lambda: (_ for _ in ()).throw(ValueError("unrelated value error")),
                "invalid",
                expected="nix-untrusted-signature",
            )
        with self.assertRaisesRegex(RefusalError, "other failure"):
            rehearsal.must_refuse(
                lambda: (_ for _ in ()).throw(RefusalError("nix-store-failed", "other failure")),
                "invalid",
                expected="nix-untrusted-signature",
            )
        rehearsal.must_refuse(
            lambda: (_ for _ in ()).throw(RefusalError("nix-untrusted-signature", "refused")),
            "invalid",
            expected="nix-untrusted-signature",
        )

    def test_real_admission_refusal_reasons(self):
        rehearsal_key = "paintedwolf-rehearsal-1:" + base64.b64encode(bytes(32)).decode()
        request = {
            "schema_version": 1,
            "mode": "production",
            "version": "1.0.0",
            "application_commit": "a" * 40,
            "flake_lock_sha256": "b" * 64,
            "system": "x86_64-linux",
            "outputs": [OUTPUT],
            "cache_prefix": "nix-cache",
        }
        rehearsal_policy = {"schema_version": 1, "mode": "rehearsal", "public_keys": [rehearsal_key]}
        with self.assertRaises(RefusalError) as mode_err:
            admission.validate_request(request, rehearsal_policy)
        self.assertEqual(mode_err.exception.reason, "trust-policy-mode-mismatch")

        prod_policy_with_rehearsal_key = {"schema_version": 1, "mode": "production", "public_keys": [rehearsal_key]}
        with self.assertRaises(RefusalError) as key_err:
            admission.validate_request(request, prod_policy_with_rehearsal_key)
        self.assertEqual(key_err.exception.reason, "rehearsal-key-in-production")

        derivation_path = OUTPUT + ".drv"
        closure = {OUTPUT: {"derivation": derivation_path}}
        derivation_doc = {
            "version": 4,
            "derivations": {
                Path(derivation_path).name: {
                    "version": 4,
                    "system": "aarch64-linux",
                    "outputs": {"out": {"path": OUTPUT}},
                }
            },
        }
        with self.assertRaises(RefusalError) as sys_err:
            admission.derivation_projection(derivation_doc, closure, request)
        self.assertEqual(sys_err.exception.reason, "derivation-system-mismatch")

        # A document without the output's derivation says nothing about its system.
        with self.assertRaises(RefusalError) as missing_err:
            admission.derivation_projection({"version": 4, "derivations": {}}, closure, request)
        self.assertEqual(missing_err.exception.reason, "derivation-missing")


if __name__ == "__main__":
    unittest.main()
