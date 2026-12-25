"""Native cache hits skip warming while compiler payloads retain real boundaries."""
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from ci_policy import cache_payload


class CachePayloadTests(unittest.TestCase):
    def test_native_cache_inputs_cover_workspace_manifests_and_the_runner_os_release(self):
        import yaml
        root = Path(__file__).resolve().parents[3]
        for family, workspace in (("rust", "lycaon-den/src-tauri"),
                                  ("decide", "lycaon/internal/decide/native"),
                                  ("generation", "lycaon/internal/generation/native"),
                                  ("document-core", "lycaon/internal/documentcore/native")):
            action = yaml.safe_load((root / f".github/actions/cache-{family}/action.yml").read_text())
            steps = action["runs"]["steps"]
            restore = next(step for step in steps if step.get("id") == "restore")
            patterns = re.findall(r"'([^']+)'", restore["with"]["key"])
            matched = {path for pattern in patterns for path in root.glob(pattern) if path.is_file()}
            required = {path for path in (root / workspace).rglob("Cargo.toml")}
            required |= set((root / workspace).rglob("build.rs"))
            self.assertTrue(required)
            self.assertLessEqual(required, matched, family)
            paths = next(step for step in steps if step.get("id") == "paths")
            prefixes = {}
            with tempfile.TemporaryDirectory() as directory:
                # Hosted runners of one OS release serve several image builds at once, so a build shares the cache
                # of its release; another release starts its own.
                for release, image in (("ubuntu24", "20261101.1"), ("ubuntu24", "20261102.1"), ("ubuntu26", "20261101.1")):
                    output = Path(directory) / f"{release}-{image}"
                    result = subprocess.run(["bash", "-e", "-c", paths["run"]], cwd=root, text=True,
                                            capture_output=True, check=False,
                                            env={**os.environ, "RUNNER_OS": "Linux", "RUNNER_ARCH": "X64",
                                                 "ImageOS": release, "ImageVersion": image,
                                                 "GITHUB_WORKSPACE": str(root), "GITHUB_OUTPUT": str(output)})
                    self.assertEqual(result.returncode, 0, result.stderr)
                    prefixes[release, image] = next(line for line in output.read_text().splitlines()
                                                    if line.startswith("prefix="))
            self.assertEqual(prefixes["ubuntu24", "20261101.1"], prefixes["ubuntu24", "20261102.1"], family)
            self.assertNotEqual(prefixes["ubuntu24", "20261101.1"], prefixes["ubuntu26", "20261101.1"], family)

    def test_ocr_engine_cache_key_binds_platform_and_pin_digest(self):
        import hashlib
        import shutil
        import yaml
        root = Path(__file__).resolve().parents[3]
        action = yaml.safe_load((root / ".github/actions/setup-ocrengine/action.yml").read_text())
        identity = next(step for step in action["runs"]["steps"] if step.get("id") == "identity")
        pin_rel = Path("lycaon/config/runtime/ocrengine/pin.yaml")

        def run_identity(workspace, arch="X64"):
            output = workspace / "github-output"
            env_file = workspace / "github-env"
            result = subprocess.run(
                ["bash", "-e", "-c", identity["run"]],
                cwd=workspace,
                text=True,
                capture_output=True,
                check=False,
                env={**os.environ, "RUNNER_OS": "Linux", "RUNNER_ARCH": arch,
                     "GITHUB_WORKSPACE": str(workspace), "GITHUB_OUTPUT": str(output),
                     "GITHUB_ENV": str(env_file), "OCRENGINE_CACHE_DIR": ""},
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            outputs = dict(line.split("=", 1) for line in output.read_text().splitlines())
            exported = dict(line.split("=", 1) for line in env_file.read_text().splitlines())
            return outputs, exported

        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory)
            (workspace / "scripts").mkdir()
            shutil.copyfile(root / "scripts/artifact_paths.py", workspace / "scripts/artifact_paths.py")
            (workspace / pin_rel).parent.mkdir(parents=True)
            original = (root / pin_rel).read_bytes()
            (workspace / pin_rel).write_bytes(original)
            first_out, first_env = run_identity(workspace)
            expected_sha = hashlib.sha256(original).hexdigest()
            self.assertEqual(first_out["cache-key"], f"ocrengine-Linux-X64-{expected_sha}")
            self.assertEqual(first_env["OCRENGINE_CACHE_DIR"], first_out["cache-directory"])

            arm_out, _ = run_identity(workspace, arch="ARM64")
            self.assertNotEqual(arm_out["cache-key"], first_out["cache-key"])

            (workspace / pin_rel).write_bytes(original + b"\n# changed\n")
            mutated_out, _ = run_identity(workspace)
            self.assertNotEqual(mutated_out["cache-key"], first_out["cache-key"])

        build_caches = (root / ".github/workflows/build-caches.yml").read_text()
        self.assertIn("steps.probe.outputs.ocrengine-cache-hit", build_caches)

    def test_all_exact_hits_skip_preparation_on_push(self):
        records = {name: dict(active=True, hit="true") for name in ("go", "rust", "analysis")}
        records["release"] = dict(active=False, hit="")
        self.assertEqual(cache_payload.status(records, "push"),
                         dict(warm=False, maintenance=False, prepare=False))
        for hit in ("false", "", None):
            with self.subTest(hit=hit):
                changed = {**records, "analysis": dict(active=True, hit=hit)}
                self.assertTrue(cache_payload.status(changed, "push")["prepare"])

    def test_source_only_changes_keep_keys_and_tool_pin_changes_warm(self):
        import analysis_tools as tools
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "lycaon").mkdir()
            (root / "scripts").mkdir()
            (root / "lycaon/go.mod").write_text("module fixture\ngo 1.26.10\n")
            pin = root / "scripts/task.sh"
            pin.write_text('TASK_VERSION="v3.51.1"\n')
            def key():
                return tools.toolchain(root) + "-task-" + tools.pin("task", root)[2]
            stored = key()
            (root / "lycaon/source.go").write_text("package fixture\n")
            self.assertEqual(key(), stored)
            self.assertFalse(cache_payload.status({"base": dict(active=True, hit="true")}, "push")["warm"])
            pin.write_text('TASK_VERSION="v3.51.2"\n')
            self.assertNotEqual(key(), stored)
            self.assertTrue(cache_payload.status({"base": dict(active=True, hit=str(key() == stored).lower())}, "push")["warm"])

    def test_maintenance_and_summary_keep_misses_visible(self):
        records = {"go": dict(active=True, hit="true"), "rust": dict(active=True, hit="false"),
                   "native": dict(active=False, hit="")}
        for event in ("schedule", "workflow_dispatch"):
            state = cache_payload.status({"go": records["go"]}, event)
            self.assertEqual(state, dict(warm=False, maintenance=True, prepare=True))
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = dict(CACHE_HITS=json.dumps(records), GITHUB_EVENT_NAME="push",
                       GITHUB_OUTPUT=str(root / "output"), GITHUB_STEP_SUMMARY=str(root / "summary"))
            with patch.dict(os.environ, env):
                cache_payload.report_status()
            self.assertIn("prepare=true", (root / "output").read_text())
            self.assertIn("| go | exact hit |", (root / "summary").read_text())
            self.assertIn("| rust | miss |", (root / "summary").read_text())
            self.assertNotIn("native", (root / "summary").read_text())

    def test_empty_lookup_results_and_targeted_workspace_cli(self):
        for records in ({}, [], {"go": dict(active=False)}):
            with self.assertRaises(ValueError):
                cache_payload.status(records, "push")
        for args, function, expected in [(["workspace", "manifest", "--target", "aarch64-apple-darwin"],
                                         "prune_workspace", (Path("manifest"), "aarch64-apple-darwin")),
                                        (["status"], "report_status", ())]:
            with patch('sys.argv', ["cache_payload", *args]), patch.object(cache_payload, function) as call:
                cache_payload.main()
                call.assert_called_once_with(*expected)

    def test_workspace_pruning_keeps_registry_dependencies(self):
        data = dict(workspace_members=["local-b", "local-a"], packages=[
            dict(id="registry-c", name="dependency"), dict(id="local-a", name="desktop"),
            dict(id="local-b", name="document-core")])
        with patch.object(cache_payload.subprocess, "run") as run:
            run.return_value.stdout = json.dumps(data)
            cache_payload.prune_workspace(Path("workspace/Cargo.toml"))
            metadata, clean = run.call_args_list
            self.assertIn("--offline", metadata.args[0])
            self.assertEqual(clean.args[0], ["cargo", "clean", "--manifest-path", "workspace/Cargo.toml", "--locked", "--offline",
                                            "--package", "desktop", "--package", "document-core"])
        with patch.object(cache_payload.subprocess, "run") as run:
            run.return_value.stdout = json.dumps(data)
            cache_payload.prune_workspace(Path("workspace/Cargo.toml"), "aarch64-apple-darwin")
            self.assertEqual(run.call_args.args[0][6:8], ["--target", "aarch64-apple-darwin"])
        for members in ([], ["missing"]):
            with patch.object(cache_payload.subprocess, "run") as run, self.assertRaises(ValueError):
                run.return_value.stdout = json.dumps({**data, "workspace_members": members})
                cache_payload.prune_workspace(Path("workspace/Cargo.toml"))
            self.assertEqual(run.call_count, 1)

    def test_declared_cache_family_budgets_fit_with_required_double_copy_headroom(self):
        total, peak = cache_payload.validate_budgets()
        self.assertGreater(total, 0)
        self.assertLessEqual(peak, cache_payload.REPOSITORY_BUDGET_MIB)
        self.assertLess(peak, cache_payload.GITHUB_CACHE_LIMIT_MIB)

        for bad in (
            {"bad": {"classification": "other", "prefix": "b-", "max_mib": 10, "max_uncompressed_mib": 10}},
            {"bad": {"classification": "speed", "prefix": "no-dash", "max_mib": 10, "max_uncompressed_mib": 10}},
            {"a": {"classification": "speed", "prefix": "dup-", "max_mib": 10, "max_uncompressed_mib": 10},
             "b": {"classification": "speed", "prefix": "dup-", "max_mib": 10, "max_uncompressed_mib": 10}},
            {"bad": {"classification": "speed", "prefix": "b-", "max_mib": 0, "max_uncompressed_mib": 10}},
            {"bad": {"classification": "speed", "prefix": "b-", "max_mib": 20, "max_uncompressed_mib": 10}},
            {"big": {"classification": "required", "prefix": "big-", "max_mib": 5000, "max_uncompressed_mib": 5000}},
        ):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                cache_payload.validate_budgets(bad)

    def test_check_size_and_check_usage_enforce_hard_caps_and_closed_membership(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            keep = root / "keep.bin"
            keep.write_bytes(b"x" * (1 * cache_payload.MIB))
            ignored = root / "incremental" / "tmp.bin"
            ignored.parent.mkdir()
            ignored.write_bytes(b"y" * (5 * cache_payload.MIB))
            missing = root / "absent"
            fake_families = {"small": {"classification": "speed", "prefix": "small-", "max_mib": 2, "max_uncompressed_mib": 2}}
            with patch.dict(cache_payload.FAMILIES, fake_families, clear=False):
                self.assertEqual(cache_payload.check_size("small", [root, missing], exclude_names=("incremental",)), 1)
                self.assertEqual(cache_payload.check_size("small", [keep]), 1)
                with self.assertRaisesRegex(ValueError, "small.*exceeding its 2 MiB budget"):
                    cache_payload.check_size("small", [root])
        with self.assertRaises(ValueError):
            cache_payload.check_size("unknown-family", [Path("/tmp")])

        # check_usage accepts compliant caches and flags oversized families, totals, and unregistered keys.
        ok = [{"key": "go-v5-Linux-X64-abc", "size_in_bytes": 400 * cache_payload.MIB, "ref": "refs/heads/main"}]
        self.assertEqual(cache_payload.check_usage(ok), [])
        over = [
            {"key": "go-v5-Linux-X64-abc", "size_in_bytes": 4362 * cache_payload.MIB, "ref": "refs/heads/main"},
            {"key": "decide-v5-Linux-X64-abc", "size_in_bytes": 5000 * cache_payload.MIB, "ref": "refs/heads/main"},
            {"key": "bun-unregistered=", "size_in_bytes": 32 * cache_payload.MIB, "ref": "refs/heads/main"},
        ]
        violations = cache_payload.check_usage(over)
        self.assertTrue(any("repository caches total" in item for item in violations))
        self.assertTrue(any("go-Linux-X64" in item for item in violations))
        self.assertTrue(any("decide-Linux-X64" in item for item in violations))
        self.assertTrue(any("unregistered cache key bun-unregistered=" in item for item in violations))
        self.assertEqual(
            cache_payload.retired_main_keys([
                *over,
                {"key": "bun-pr-leak=", "size_in_bytes": 32 * cache_payload.MIB, "ref": "refs/heads/topic"},
            ]),
            ["bun-unregistered="],
        )

    def test_cli_budget_subcommands_fail_loudly_when_over_cap(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            payload = root / "file.bin"
            payload.write_bytes(b"z" * (2 * cache_payload.MIB))
            caches_json = root / "caches.json"
            caches_json.write_text(
                json.dumps({"actions_caches": [{"key": "go-v5-Linux-X64-a", "size_in_bytes": 100 * cache_payload.MIB, "ref": "refs/heads/main"}]})
                + "\n"
                + json.dumps({"actions_caches": [{"key": "ocrengine-Linux-X64-a", "size_in_bytes": 30 * cache_payload.MIB, "ref": "refs/heads/main"}]})
            )
            with patch("sys.argv", ["cache_payload", "check-size", str(payload), "--family", "go-Linux-X64"]):
                cache_payload.main()
            with patch("sys.argv", ["cache_payload", "check-usage", str(caches_json)]):
                cache_payload.main()
            with patch("sys.argv", ["cache_payload", "retired-keys", str(caches_json)]):
                cache_payload.main()

            fake_families = {"tiny": {"classification": "speed", "prefix": "tiny-", "max_mib": 1, "max_uncompressed_mib": 1}}
            with patch.dict(cache_payload.FAMILIES, fake_families, clear=False), \
                    patch("sys.argv", ["cache_payload", "check-size", str(payload), "--family", "tiny"]), \
                    self.assertRaises(SystemExit) as exited:
                cache_payload.main()
            self.assertEqual(exited.exception.code, 1)

            caches_json.write_text(json.dumps({
                "actions_caches": [{"key": "go-v5-Linux-X64-big", "size_in_bytes": 1500 * cache_payload.MIB, "ref": "refs/heads/main"}]
            }))
            with patch("sys.argv", ["cache_payload", "check-usage", str(caches_json)]), \
                    self.assertRaises(SystemExit) as exited:
                cache_payload.main()
            self.assertEqual(exited.exception.code, 1)

            for bad_args in (
                ["workspace"], ["check-size", str(payload)],
                ["check-usage"], ["retired-keys"],
            ):
                with patch("sys.argv", ["cache_payload", *bad_args]), self.assertRaises(SystemExit):
                    cache_payload.main()

    def test_every_cache_save_under_github_enforces_budget_prune_order_and_diagnostics(self):
        import yaml
        root = Path(__file__).resolve().parents[3]
        required_actions = {
            "setup-webkit-atspi-images", "setup-reference-userlands", "setup-opengrep", "setup-ocrengine",
            "setup-linux-native", "cache-analysis-tools", "cache-notices-tools",
        }
        discovered_saves = set()
        for path in sorted((root / ".github/actions").glob("*/action.yml")):
            name = path.parent.name
            text = path.read_text()
            steps = yaml.safe_load(text)["runs"]["steps"]
            save_indices = [i for i, s in enumerate(steps) if str(s.get("uses", "")).startswith("actions/cache/save@")]
            if not save_indices:
                continue
            discovered_saves.add(name)
            prune_indices = [i for i, s in enumerate(steps) if s.get("uses") == "./.github/actions/cache-prune"]
            budget_indices = [i for i, s in enumerate(steps) if "cache_payload check-size" in str(s.get("run", ""))]
            self.assertEqual(len(prune_indices), len(save_indices), name)
            self.assertEqual(len(budget_indices), len(save_indices), name)
            for budget_i, save_i in zip(budget_indices, save_indices):
                self.assertLess(budget_i, save_i, name)
            for prune_i, save_i in zip(prune_indices, save_indices):
                family_arg = str(steps[prune_i]["with"]["family"])
                self.assertNotIn("steps.paths.outputs.", family_arg, f"{name}: prune must use stable family prefix")
                if name in required_actions:
                    self.assertGreater(prune_i, save_i, name)
                    self.assertEqual(str(steps[prune_i]["with"]["keep"]), "1", name)
                else:
                    self.assertLess(prune_i, save_i, name)
                    self.assertEqual(str(steps[prune_i]["with"]["keep"]), "0", name)
            if name in required_actions:
                self.assertIn("Required input cache missing:", text, name)
        self.assertTrue(required_actions <= discovered_saves)

        # No workflow saves caches directly outside the audited composite actions, and setup-bun never writes caches.
        for wf in sorted((root / ".github/workflows").glob("*.yml")):
            data = yaml.safe_load(wf.read_text())
            for job in (data.get("jobs") or {}).values():
                for step in job.get("steps") or []:
                    uses = str(step.get("uses", ""))
                    self.assertFalse(uses.startswith("actions/cache/save@"), f"{wf.name} saves cache directly")
                    if uses.startswith("oven-sh/setup-bun@"):
                        self.assertEqual(str((step.get("with") or {}).get("no-cache")).lower(), "true", wf.name)

        setup_ver = yaml.safe_load((root / ".github/actions/setup-verification/action.yml").read_text())
        bun_step = next(s for s in setup_ver["runs"]["steps"] if str(s.get("uses", "")).startswith("oven-sh/setup-bun@"))
        self.assertEqual(str(bun_step["with"]["no-cache"]).lower(), "true")

        # Go build cache keys on module locks + UTC day without exact-key, and publishes before lint.
        cache_go_doc = yaml.safe_load((root / ".github/actions/cache-go/action.yml").read_text())
        self.assertNotIn("exact-key", cache_go_doc.get("inputs") or {})
        cache_go = (root / ".github/actions/cache-go/action.yml").read_text()
        self.assertNotIn("lycaon/**/*.go", cache_go)
        self.assertIn("date -u +%Y-%m-%d", cache_go)

        # Expand composite actions called by build-caches.yml so any nested save (such as inside
        # setup-verification) is audited: no required cache save may come after any speed cache save.
        build_caches = yaml.safe_load((root / ".github/workflows/build-caches.yml").read_text())
        ver_steps = build_caches["jobs"]["verification"]["steps"]
        speed_actions = {
            "cache-go", "cache-modules", "cache-rust", "cache-decide",
            "cache-generation", "cache-document-core", "cache-lint-diagnostics", "cache-bun",
        }

        def expand_saves(steps, saving=False):
            found = []
            for step in steps:
                uses = str(step.get("uses", ""))
                with_map = step.get("with") or {}
                if uses.startswith("actions/cache/save@"):
                    if saving:
                        found.append(("direct", uses))
                elif uses.startswith("./.github/actions/"):
                    child = uses.removeprefix("./.github/actions/")
                    child_save = (
                        str(with_map.get("save", "")).lower() == "true"
                        or "save-caches" in with_map
                        or (saving and "${{ inputs.save" in str(with_map.get("save", "")))
                    )
                    if child in required_actions | speed_actions:
                        if child_save:
                            found.append((child, "required" if child in required_actions else "speed"))
                    else:
                        child_steps = yaml.safe_load((root / f".github/actions/{child}/action.yml").read_text())["runs"]["steps"]
                        found.extend(expand_saves(child_steps, saving=child_save))
            return found

        expanded = expand_saves(ver_steps)
        required_save_indices = [i for i, (_name, kind) in enumerate(expanded) if kind == "required"]
        speed_save_indices = [i for i, (_name, kind) in enumerate(expanded) if kind == "speed"]
        self.assertTrue(required_save_indices)
        self.assertTrue(speed_save_indices)
        self.assertFalse(any(name == "direct" for name, _kind in expanded), expanded)
        self.assertLess(max(required_save_indices), min(speed_save_indices), expanded)
        go_save_i = next(i for i, s in enumerate(ver_steps) if s.get("uses") == "./.github/actions/cache-go")
        lint_i = next(i for i, s in enumerate(ver_steps) if s.get("id") == "diagnostics")
        self.assertLess(go_save_i, lint_i)

        # build-caches usage job waits for both verification and native-arm64; native-arm64 can prune.
        self.assertEqual(set(build_caches["jobs"]["usage"]["needs"]), {"verification", "native-arm64"})
        self.assertEqual(build_caches["jobs"]["native-arm64"]["permissions"]["actions"], "write")
