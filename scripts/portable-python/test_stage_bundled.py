"""Contract tests for scripts/portable-python/stage-bundled.sh."""

import json
import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path


HERE = Path(__file__).resolve().parent
STAGE_BUNDLED = HERE / "stage-bundled.sh"


class StageBundledPathResolutionTest(unittest.TestCase):
    def _run_with_stub_go(self, caller_cwd: Path, extra_args: list[str]) -> dict:
        with tempfile.TemporaryDirectory() as bin_dir:
            log_file = Path(bin_dir) / "go-args.json"
            stub_go = Path(bin_dir) / "go"
            stub_go.write_text(
                "#!/usr/bin/env python3\n"
                "import json, os, sys\n"
                f"with open({str(log_file)!r}, 'w', encoding='utf-8') as f:\n"
                "    json.dump({'cwd': os.getcwd(), 'args': sys.argv[1:]}, f)\n",
                encoding="utf-8",
            )
            stub_go.chmod(stub_go.stat().st_mode | stat.S_IXUSR)
            env = os.environ.copy()
            env["PATH"] = f"{bin_dir}:{env.get('PATH', '')}"
            proc = subprocess.run(
                ["bash", str(STAGE_BUNDLED), *extra_args],
                cwd=caller_cwd,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            return json.loads(log_file.read_text(encoding="utf-8"))

    def test_resolves_relative_paths_from_caller_cwd_before_entering_lycaon(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            caller = Path(tmp) / "caller-root"
            caller.mkdir()
            recorded = self._run_with_stub_go(
                caller,
                [
                    "--manifest", "manifests/custom.yaml",
                    "--root", "out/stage-root",
                    "--cache-dir", "tmp/cache",
                    "--image-source", "dist/image.tar.gz",
                    "--artifact-dir", "dist/artifacts",
                    "--target", "x86_64-unknown-linux-gnu",
                ],
            )
            args = recorded["args"]
            self.assertEqual(Path(recorded["cwd"]).resolve(), (HERE.parents[1] / "lycaon").resolve())
            resolved_caller = caller.resolve()
            flag_values = {args[i]: args[i + 1] for i in range(len(args) - 1) if args[i].startswith("-")}
            self.assertEqual(Path(flag_values["-manifest"]).resolve(), resolved_caller / "manifests/custom.yaml")
            self.assertEqual(Path(flag_values["-root"]).resolve(), resolved_caller / "out/stage-root")
            self.assertEqual(Path(flag_values["-cache-dir"]).resolve(), resolved_caller / "tmp/cache")
            self.assertEqual(Path(flag_values["-image-source"]).resolve(), resolved_caller / "dist/image.tar.gz")
            self.assertEqual(Path(flag_values["-artifact-dir"]).resolve(), resolved_caller / "dist/artifacts")

    def test_preserves_url_image_source_untouched(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            caller = Path(tmp)
            url = "https://releases.example.invalid/portable-python-image.tar.gz"
            recorded = self._run_with_stub_go(
                caller,
                [
                    "--root", "stage-out",
                    "--image-source", url,
                    "--target", "aarch64-apple-darwin",
                ],
            )
            args = recorded["args"]
            flag_values = {args[i]: args[i + 1] for i in range(len(args) - 1) if args[i].startswith("-")}
            self.assertEqual(flag_values["-image-source"], url)


if __name__ == "__main__":
    unittest.main()
