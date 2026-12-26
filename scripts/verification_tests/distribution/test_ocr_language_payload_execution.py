"""Staging must verify every pinned language, including additional payloads."""

import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import tarfile
import unittest

ROOT = Path(__file__).resolve().parents[3]


class OCRLanguagePayloadTests(unittest.TestCase):
    def test_empty_and_duplicate_language_maps_fail_with_pin_diagnostics(self):
        for mapping, diagnostic in [("", "incomplete or oversized OCR pin"),
                                    ("  eng_traineddata:\n    sha256: " + "a" * 64 +
                                     "\n    bytes: 1\n" + "  eng_traineddata:\n", "duplicate trained data")]:
            with self.subTest(diagnostic=diagnostic), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                (root / "scripts").mkdir()
                shutil.copyfile(ROOT / "scripts/ocrengine-fetch.sh", root / "scripts/ocrengine-fetch.sh")
                pin = root / "lycaon/config/runtime/ocrengine/pin.yaml"
                pin.parent.mkdir(parents=True)
                pin.write_text("engine_version: fixture\ntrained_data:\n" + mapping +
                               "platforms:\n  linux-amd64:\n    url: fixture\n")
                result = subprocess.run(["bash", str(root / "scripts/ocrengine-fetch.sh"), "--target",
                                         "x86_64-unknown-linux-gnu", "--archive", str(root / "absent")],
                                        env={**os.environ, "OCRENGINE_DEST": str(root / "staged")},
                                        text=True, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(diagnostic, result.stderr)
                self.assertNotIn("unbound variable", result.stderr)
                self.assertFalse((root / "staged").exists())

    def test_cached_tree_checks_each_language_before_reuse(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            (root / "scripts").mkdir()
            shutil.copyfile(ROOT / "scripts/ocrengine-fetch.sh", root / "scripts/ocrengine-fetch.sh")
            pin_dir = root / "lycaon/config/runtime/ocrengine"
            pin_dir.mkdir(parents=True)
            destination = root / "staged"
            (destination / "bin").mkdir(parents=True)
            (destination / "tessdata").mkdir()
            binary = destination / "bin/tesseract"
            binary.write_bytes(b"#!/bin/sh\nexit 0\n")
            binary.chmod(0o755)
            (destination / "VERSION").write_text("fixture")
            data = []
            for language in ("eng", "osd", "deu"):
                payload = destination / ("tessdata/" + language + ".traineddata")
                payload.write_bytes(language.encode())
                data.append(f"  {language}_traineddata:\n    sha256: {hashlib.sha256(payload.read_bytes()).hexdigest()}\n    bytes: 3\n")
            pin = ("engine_version: fixture\nproducer:\n  repository: fixture/ocr\n  tag: vfixture\n"
                   "recognition_languages: [eng, deu]\ntrained_data:\n" + "".join(data) +
                   "platforms:\n  linux-amd64:\n    url: https://github.com/fixture/ocr/releases/download/vfixture/engine.tar.gz\n"
                   "    sha256: " + "a" * 64 + "\n    bytes: 1\n    binary_sha256: " +
                   hashlib.sha256(binary.read_bytes()).hexdigest() + f"\n    binary_bytes: {binary.stat().st_size}\n")
            (pin_dir / "pin.yaml").write_text(pin)
            command = ["bash", str(root / "scripts/ocrengine-fetch.sh"), "--target", "x86_64-unknown-linux-gnu",
                       "--archive", str(root / "absent-offline-archive")]
            environment = {**os.environ, "OCRENGINE_DEST": str(destination)}
            result = subprocess.run(command, env=environment, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("already at fixture", result.stderr)
            (destination / "tessdata/deu.traineddata").write_bytes(b"bad")
            result = subprocess.run(command, env=environment, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0, "an altered extra language was accepted as verified")

    def test_offline_archive_import_verifies_every_language_before_replacing_destination(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            (root / "scripts").mkdir()
            shutil.copyfile(ROOT / "scripts/ocrengine-fetch.sh", root / "scripts/ocrengine-fetch.sh")
            pin_dir = root / "lycaon/config/runtime/ocrengine"
            pin_dir.mkdir(parents=True)
            producer = root / "producer/ocr"
            (producer / "bin").mkdir(parents=True)
            (producer / "tessdata").mkdir()
            binary = producer / "bin/tesseract"
            binary.write_bytes(b"#!/bin/sh\nexit 0\n")
            binary.chmod(0o755)
            (producer / "VERSION").write_text("fixture")
            entries = []
            for language in ("eng", "osd", "deu"):
                payload = producer / "tessdata" / (language + ".traineddata")
                payload.write_bytes(language.encode())
                entries.append(f"  {language}_traineddata:\n    sha256: {hashlib.sha256(payload.read_bytes()).hexdigest()}\n    bytes: 3\n")
            archive = root / "producer.tar.gz"
            with tarfile.open(archive, "w:gz") as stream:
                stream.add(producer, arcname="ocr")

            def write_pin(target_archive):
                pin = ("engine_version: fixture\nproducer:\n  repository: fixture/ocr\n  tag: vfixture\n"
                       "recognition_languages: [eng, deu]\ntrained_data:\n" + "".join(entries) +
                       "platforms:\n  linux-amd64:\n    url: https://github.com/fixture/ocr/releases/download/vfixture/engine.tar.gz\n"
                       "    sha256: " + hashlib.sha256(target_archive.read_bytes()).hexdigest() +
                       f"\n    bytes: {target_archive.stat().st_size}\n    binary_sha256: " + hashlib.sha256(binary.read_bytes()).hexdigest() +
                       f"\n    binary_bytes: {binary.stat().st_size}\n")
                (pin_dir / "pin.yaml").write_text(pin)

            write_pin(archive)
            destination = root / "staged"
            command = ["bash", str(root / "scripts/ocrengine-fetch.sh"), "--target", "x86_64-unknown-linux-gnu",
                       "--archive", str(archive)]
            environment = {**os.environ, "OCRENGINE_DEST": str(destination)}
            result = subprocess.run(command, env=environment, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual((destination / "tessdata/deu.traineddata").read_bytes(), b"deu")

            # An archive whose bundled model differs from or omits a pinned language fails without overwriting destination.
            (destination / "VERSION").write_text("previous")
            (producer / "tessdata/deu.traineddata").write_bytes(b"bad")
            with tarfile.open(archive, "w:gz") as stream:
                stream.add(producer, arcname="ocr")
            write_pin(archive)
            result = subprocess.run(command, env=environment, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual((destination / "VERSION").read_text(), "previous")

            (producer / "tessdata/deu.traineddata").unlink()
            with tarfile.open(archive, "w:gz") as stream:
                stream.add(producer, arcname="ocr")
            write_pin(archive)
            result = subprocess.run(command, env=environment, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual((destination / "VERSION").read_text(), "previous")

    def test_cache_dir_restores_verified_tree_offline_and_rejects_corruption(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            (root / "scripts/lib").mkdir(parents=True)
            shutil.copyfile(ROOT / "scripts/ocrengine-fetch.sh", root / "scripts/ocrengine-fetch.sh")
            # Fail immediately if the fetch script attempts any network download.
            download = root / "scripts/lib/download.sh"
            download.write_text("#!/usr/bin/env bash\necho 'unexpected network download' >&2\nexit 99\n")
            download.chmod(0o755)
            pin_dir = root / "lycaon/config/runtime/ocrengine"
            pin_dir.mkdir(parents=True)

            cache_dir = root / "cache"
            (cache_dir / "bin").mkdir(parents=True)
            (cache_dir / "tessdata").mkdir()
            binary = cache_dir / "bin/tesseract"
            binary.write_bytes(b"#!/bin/sh\nexit 0\n")
            binary.chmod(0o755)
            (cache_dir / "VERSION").write_text("fixture")
            entries = []
            for language in ("eng", "osd", "deu"):
                payload = cache_dir / ("tessdata/" + language + ".traineddata")
                payload.write_bytes(language.encode())
                entries.append(
                    f"  {language}_traineddata:\n    sha256: {hashlib.sha256(payload.read_bytes()).hexdigest()}\n"
                    f"    bytes: 3\n"
                )
            pin = (
                "engine_version: fixture\nproducer:\n  repository: fixture/ocr\n  tag: vfixture\n"
                "recognition_languages: [eng, deu]\ntrained_data:\n" + "".join(entries) +
                "platforms:\n  linux-amd64:\n    url: https://github.com/fixture/ocr/releases/download/vfixture/engine.tar.gz\n"
                "    sha256: " + "b" * 64 + "\n    bytes: 1\n    binary_sha256: " +
                hashlib.sha256(binary.read_bytes()).hexdigest() + f"\n    binary_bytes: {binary.stat().st_size}\n"
            )
            (pin_dir / "pin.yaml").write_text(pin)

            destination = root / "staged"
            command = ["bash", str(root / "scripts/ocrengine-fetch.sh"), "--target", "x86_64-unknown-linux-gnu"]
            environment = {**os.environ, "OCRENGINE_DEST": str(destination), "OCRENGINE_CACHE_DIR": str(cache_dir)}
            result = subprocess.run(command, env=environment, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("restored", result.stderr)
            self.assertEqual((destination / "tessdata/deu.traineddata").read_bytes(), b"deu")

            # Removing the cache and re-running with a verified destination repopulates the cache offline.
            shutil.rmtree(cache_dir)
            result = subprocess.run(command, env=environment, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("already at fixture", result.stderr)
            self.assertEqual((cache_dir / "tessdata/deu.traineddata").read_bytes(), b"deu")

            # A corrupted cached model is refused instead of staged.
            shutil.rmtree(destination)
            (cache_dir / "tessdata/deu.traineddata").write_bytes(b"bad")
            result = subprocess.run(command, env=environment, text=True, capture_output=True)
            self.assertEqual(result.returncode, 99, result.stderr)
            self.assertFalse(destination.exists())
