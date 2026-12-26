"""Complete resource seals catch changes outside the executable inventory."""
import importlib.util
import json
from pathlib import Path
import tempfile
import types
import unittest

from linux_release.payload_inventory import tree

SPEC = importlib.util.spec_from_file_location("native_manifest_owner", Path(__file__).resolve().parents[2] / "linux-package-manifest.py")
OWNER = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(OWNER)


class CompletePayloadTests(unittest.TestCase):
    def test_seal_and_verify_bind_non_executable_resources_and_links(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            payload = root / OWNER.INSTALL_ROOT.lstrip("/")
            required = [OWNER.SHELL_EXECUTABLE, *(OWNER.INSTALL_ROOT + "/bin/" + name for name in OWNER.HELPERS),
                        *("/usr/bin/" + name for name in OWNER.ENTRY_POINTS), OWNER.BOOTSTRAP["path"]]
            for name in required:
                target = root / name.lstrip("/")
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(b"#!/bin/sh\nexit 0\n")
                target.chmod(0o755)
            resources = payload / "engine-root/browser/resources"
            resources.mkdir(parents=True)
            resource = resources / "settings.json"
            resource.write_bytes(b'{"resource":"original"}')
            resource.chmod(0o644)
            alias = resources / "settings-link"
            alias.symlink_to("settings.json")
            for directory in payload.rglob("*"):
                if directory.is_dir() and not directory.is_symlink():
                    directory.chmod(0o755)
            manifest = {"format_version": OWNER.FORMAT_VERSION, "package": OWNER.PACKAGE_NAME,
                        "version": "1.0.2", "architecture": "x86_64", "install_root": OWNER.INSTALL_ROOT,
                        "executables": [OWNER.entry(name, root / name.lstrip("/")) for name in required],
                        "payload": tree(payload)}
            (payload / "manifest.json").write_text(json.dumps(manifest))
            args = types.SimpleNamespace(tree=root, version="1.0.2", architecture="x86_64")
            self.assertEqual(OWNER.seal_tree(args), 0)
            self.assertEqual(OWNER.verify_tree(args), 0)
            for section in (None, "executables", "payload"):
                row = manifest if section is None else manifest[section][0]
                for field in (*row, "unexpected"):
                    with self.subTest(section=section, field=field):
                        changed = json.loads(json.dumps(manifest))
                        target = changed if section is None else changed[section][0]
                        if field == "unexpected":
                            target[field] = None
                        else:
                            del target[field]
                        with self.assertRaises(ValueError):
                            OWNER.validate(changed)
            for size in (True, 1.0, None, -1):
                changed = json.loads(json.dumps(manifest))
                changed["executables"][0]["size"] = size
                with self.subTest(size=size), self.assertRaises(ValueError):
                    OWNER.validate(changed)
            crowded = json.loads(json.dumps(manifest))
            row = crowded["executables"][0]
            extra = [{**row, "path": f"/usr/lib/extra-{index}"}
                     for index in range(OWNER.MAX_EXECUTABLES - len(crowded["executables"]))]
            crowded["executables"] += extra
            OWNER.validate(crowded)
            crowded["executables"].append({**row, "path": "/usr/lib/one-more"})
            with self.assertRaisesRegex(ValueError, "limit"):
                OWNER.validate(crowded)
            original = resource.read_bytes()
            resource.write_bytes(b'{"resource":"replaced"}')
            with self.assertRaisesRegex(ValueError, "payload"):
                OWNER.verify_tree(args)
            resource.write_bytes(original)
            alias.unlink(); alias.symlink_to("../missing")
            with self.assertRaisesRegex(ValueError, "symlink"):
                OWNER.verify_tree(args)

    def test_inventory_never_traverses_out_of_generation_links(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            for target in ("../foreign", "/nix/store/foreign", "cycle"):
                link = root / "cycle"
                link.symlink_to(target)
                with self.assertRaises(ValueError):
                    tree(root)
                link.unlink()

    def test_verify_tree_rejects_oversized_manifest_with_bounded_read(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "opt" / "painted-wolf-code"
            root.mkdir(parents=True)
            manifest_path = root / "manifest.json"
            manifest_path.write_bytes(b" " * (OWNER.MAX_MANIFEST_BYTES + 1))
            with self.assertRaisesRegex(ValueError, "outside 1\\.\\."):
                OWNER.verify_tree(types.SimpleNamespace(tree=Path(tmp), version=None, architecture=None))
