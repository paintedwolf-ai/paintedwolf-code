"""Prepared release artifacts are accepted only for the exact source commit and tree they were built from."""

import copy
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch
import zipfile
import zlib

import yaml

from linux_release.candidates import matrix, verify
import release_preparation as preparation

ROOT = Path(__file__).resolve().parents[3]
REPOSITORY = "owner/repo"
IDENTITY = 7


def commit(directory: Path, message: str) -> str:
    subprocess.run(["git", "add", "."], cwd=directory, check=True)
    subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
                    "commit", "-qm", message], cwd=directory, check=True)
    return subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=directory, text=True).strip()


class SourceFixture(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.checkout = self.root / "checkout"
        self.checkout.mkdir()
        subprocess.run(["git", "init", "-q"], cwd=self.checkout, check=True)
        (self.checkout / "source.txt").write_text("first\n")
        self.first = commit(self.checkout, "First")
        (self.checkout / "source.txt").write_text("second\n")
        self.second = commit(self.checkout, "Second")
        previous = Path.cwd()
        os.chdir(self.checkout)
        self.addCleanup(os.chdir, previous)
        self.plan = preparation.plan(json.loads((ROOT / "packaging/release-platforms.json").read_text()))

    def artifact(self, name: str, kind: str = "linux-packages", source: str | None = None) -> Path:
        directory = self.root / name
        (directory / "cache").mkdir(parents=True)
        (directory / "package.deb").write_bytes(b"package bytes")
        (directory / "cache" / "closure.nar").write_bytes(b"closure bytes")
        preparation.stamp(directory, name, kind, source or self.second)
        return directory


class PlanTests(SourceFixture):
    def test_catalog_yields_two_package_sets_two_closures_and_one_unsigned_app(self):
        self.assertEqual(preparation.names(self.plan), {
            "prepared-linux-x86_64": "linux-packages", "prepared-linux-aarch64": "linux-packages",
            "prepared-nix-x86_64-linux": "nix-closure", "prepared-nix-aarch64-linux": "nix-closure",
            "prepared-darwin-aarch64": "macos-app"})
        runners = {row["system"]: row["runner"] for row in self.plan["nix"]["include"]}
        self.assertEqual(runners, {"x86_64-linux": "ubuntu-24.04", "aarch64-linux": "ubuntu-24.04-arm"})

    def test_catalog_without_one_public_macos_row_is_refused(self):
        catalog = json.loads((ROOT / "packaging/release-platforms.json").read_text())
        for row in catalog["platforms"]:
            if row["goos"] == "darwin":
                row["publication"] = "candidate"
        with self.assertRaises(ValueError):
            preparation.plan(catalog)


class StampTests(SourceFixture):
    def test_stamp_records_commit_tree_and_digest_of_every_file(self):
        directory = self.artifact("prepared-linux-x86_64")
        record = json.loads((directory / preparation.STAMP).read_text())
        tree = subprocess.check_output(["git", "rev-parse", self.second + "^{tree}"], text=True).strip()
        self.assertEqual((record["source_commit"], record["source_tree"]), (self.second, tree))
        self.assertEqual([row["path"] for row in record["files"]], ["cache/closure.nar", "package.deb"])
        self.assertEqual(preparation.verify(directory, "prepared-linux-x86_64", self.second, tree)["digest"], record["digest"])

    def test_stamp_refuses_a_checkout_of_another_commit(self):
        with self.assertRaises(preparation.Refused):
            self.artifact("prepared-linux-x86_64", source=self.first)

    def test_consumer_refuses_another_source_or_changed_bytes(self):
        tree = preparation.source_tree(self.second)
        mutations = {
            "commit": lambda directory: preparation.verify(directory, "prepared-linux-x86_64", self.first,
                                                           preparation.source_tree(self.first)),
            "tree": lambda directory: preparation.verify(directory, "prepared-linux-x86_64", self.second,
                                                         preparation.source_tree(self.first)),
            "name": lambda directory: preparation.verify(directory, "prepared-linux-aarch64", self.second, tree),
            "changed": lambda directory: ((directory / "package.deb").write_bytes(b"other bytes"),
                                          preparation.verify(directory, "prepared-linux-x86_64", self.second, tree)),
            "added": lambda directory: ((directory / "extra.rpm").write_bytes(b"extra"),
                                        preparation.verify(directory, "prepared-linux-x86_64", self.second, tree)),
            "removed": lambda directory: ((directory / "cache" / "closure.nar").unlink(),
                                          preparation.verify(directory, "prepared-linux-x86_64", self.second, tree)),
            "linked": lambda directory: ((directory / "link").symlink_to(directory / "package.deb"),
                                         preparation.verify(directory, "prepared-linux-x86_64", self.second, tree)),
            "other preparation": lambda directory: preparation.verify(
                directory, "prepared-linux-x86_64", self.second, tree, "sha256:" + "0" * 64),
        }
        for label, mutate in mutations.items():
            with self.subTest(label), self.assertRaises(preparation.Refused):
                mutate(self.artifact(f"case-{label}/prepared-linux-x86_64"))

    def test_verify_cli_exits_nonzero_for_another_commit(self):
        directory = self.artifact("prepared-nix-x86_64-linux", "nix-closure")
        command = [sys.executable, "-m", "release_preparation", "verify", "--artifact", str(directory),
                   "--name", "prepared-nix-x86_64-linux", "--source-commit"]
        environment = {**os.environ, "PYTHONPATH": str(ROOT / "scripts")}
        accepted = subprocess.run([*command, self.second], env=environment, capture_output=True, text=True)
        self.assertEqual(accepted.returncode, 0, accepted.stderr)
        refused = subprocess.run([*command, self.first], env=environment, capture_output=True, text=True)
        self.assertEqual(refused.returncode, 1)


class ReceiptFixture(SourceFixture):
    def stamps(self, source=None):
        stamps = self.root / "stamps"
        for name, kind in preparation.names(self.plan).items():
            directory = self.artifact(name, kind, source)
            (stamps / name).mkdir(parents=True, exist_ok=True)
            (stamps / name / preparation.STAMP).write_text((directory / preparation.STAMP).read_text())
        return stamps

    def listed(self):
        return [{"id": index, "name": name, "expired": False}
                for index, name in enumerate(sorted(preparation.names(self.plan)), start=100)]

    def environment(self):
        return {"GITHUB_REPOSITORY": REPOSITORY, "GITHUB_RUN_ID": "50", "GITHUB_RUN_ATTEMPT": "1", "GITHUB_SHA": self.second}


class ReceiptTests(ReceiptFixture):
    def test_receipt_lists_every_artifact_with_its_retained_identity_and_digest(self):
        record = preparation.receipt(self.stamps(), self.plan, self.second, self.environment(), self.listed())
        self.assertEqual(record["source_commit"], self.second)
        self.assertEqual(len(record["artifacts"]), 5)
        self.assertTrue(all(row["artifact_id"] >= 100 and row["digest"].startswith("sha256:") for row in record["artifacts"]))

    def test_receipt_command_records_the_receipt_and_each_artifact_id_and_digest(self):
        stamps, output = self.stamps(), self.root / "output"
        environment = {**self.environment(), "GITHUB_OUTPUT": str(output)}
        with patch.dict(os.environ, environment), patch.object(preparation, "pages", return_value=self.listed()):
            self.assertEqual(preparation.main(["receipt", "--stamps", str(stamps), "--plan", json.dumps(self.plan),
                                               "--source-commit", self.second, "--output", str(self.root / "r.json")]), 0)
        record = json.loads((self.root / "r.json").read_text())
        artifacts = json.loads(output.read_text().removeprefix("artifacts="))
        self.assertEqual(artifacts, {row["name"]: {"id": row["artifact_id"], "digest": row["digest"]}
                                     for row in record["artifacts"]})
        preparation.verify(self.root / "prepared-linux-x86_64", "prepared-linux-x86_64", self.second,
                           preparation.source_tree(self.second), artifacts["prepared-linux-x86_64"]["digest"])

    def test_receipt_refuses_a_missing_artifact_or_a_stamp_of_another_source(self):
        stamps = self.stamps()
        with self.assertRaises(preparation.Refused):
            preparation.receipt(stamps, self.plan, self.second, self.environment(), self.listed()[1:])
        with self.assertRaises(preparation.Refused):
            preparation.receipt(stamps, self.plan, self.first, self.environment(), self.listed())


class ReuseTests(ReceiptFixture):
    def setUp(self):
        super().setUp()
        self.record = preparation.receipt(self.stamps(), self.plan, self.second, self.environment(), self.listed())
        self.run = {"id": 50, "event": "workflow_dispatch", "head_sha": self.second}
        self.row = {"id": 900, "name": preparation.RECEIPT + self.second, "expired": False, "size_in_bytes": 600,
                    "workflow_run": {"id": 50, "repository_id": IDENTITY, "head_repository_id": IDENTITY}}
        self.main = {self.second}

    def archive(self, record):
        output = io.BytesIO()
        with zipfile.ZipFile(output, "w") as archive:
            archive.writestr("receipt.json", json.dumps(record))
        return output.getvalue()

    def find(self, source=None, rows=None, run=None, record=None, listed=None, run_id=None,
             archives=None):
        source = source or self.second

        def api(path):
            if path == f"repos/{REPOSITORY}":
                return {"id": IDENTITY}
            if path.startswith(f"repos/{REPOSITORY}/actions/artifacts?name="):
                name = path.partition("name=")[2].partition("&")[0]
                return {"artifacts": [row for row in ([self.row] if rows is None else rows) if row["name"] == name]}
            if path.startswith(f"repos/{REPOSITORY}/actions/runs/"):
                return run or self.run
            if path.startswith(f"repos/{REPOSITORY}/compare/"):
                base = path.rpartition("/")[2].partition("...")[0]
                return {"status": "ahead" if base in self.main else "diverged"}
            raise AssertionError(path)

        with patch.object(preparation, "api", side_effect=api), \
                patch.object(preparation, "pages", return_value=self.listed() if listed is None else listed):
            return preparation.find(REPOSITORY, source, self.plan, run_id=run_id,
                                    fetch=lambda artifact: (archives or {}).get(artifact) or self.archive(
                                        self.record if record is None else record))

    def test_second_call_for_the_same_commit_and_tree_reuses_the_receipt(self):
        self.assertEqual(self.find(), self.record)

    def test_a_damaged_newer_receipt_does_not_hide_the_intact_older_one(self):
        output = io.BytesIO()
        with zipfile.ZipFile(output, "w", zipfile.ZIP_DEFLATED) as archive:
            archive.writestr("receipt.json", json.dumps(self.record))
        damaged = bytearray(output.getvalue())
        # The compressed data follows the 30-byte local header and the file name. 0xFF is no valid block type.
        damaged[30 + len("receipt.json")] = 0xFF
        with self.assertRaises(zlib.error):
            preparation.decode(bytes(damaged))
        rows = [{**self.row, "id": 901}, self.row]
        self.assertEqual(self.find(rows=rows, archives={901: bytes(damaged)}), self.record)

    def test_a_required_run_is_the_only_one_read(self):
        self.assertEqual(self.find(run_id=50), self.record)
        self.assertIsNone(self.find(run_id=51))

    def test_call_for_another_commit_builds(self):
        self.assertIsNone(self.find(source=self.first))
        renamed = {**self.row, "name": preparation.RECEIPT + self.first}
        self.assertIsNone(self.find(source=self.first, rows=[renamed]))

    def test_untrusted_or_incomplete_evidence_is_never_reused(self):
        cases = {
            "fork": dict(rows=[{**self.row, "workflow_run": {**self.row["workflow_run"], "head_repository_id": 99}}]),
            "expired": dict(rows=[{**self.row, "expired": True}]),
            "oversized": dict(rows=[{**self.row, "size_in_bytes": preparation.RECEIPT_LIMIT + 1}]),
            "pull request": dict(run={**self.run, "event": "pull_request"}),
            "unreviewed controller": dict(run={**self.run, "head_sha": self.first},
                                          record={**self.record, "controller_commit": self.first}),
            "other run": dict(record={**self.record, "run_id": 51}),
            "other tree": dict(record={**self.record, "source_tree": "0" * 40}),
            "missing artifact": dict(listed=self.listed()[1:]),
            "expired artifact": dict(listed=[{**row, "expired": True} for row in self.listed()]),
            "missing kind": dict(record={**self.record, "artifacts": self.record["artifacts"][1:]}),
        }
        for label, change in cases.items():
            with self.subTest(label):
                self.assertIsNone(self.find(**change))

    def test_resolve_reports_reuse_and_builds_when_the_lookup_fails(self):
        output = self.root / "output"
        environment = {"GITHUB_REPOSITORY": REPOSITORY, "GITHUB_RUN_ID": "60", "GITHUB_OUTPUT": str(output)}
        with patch.dict(os.environ, environment), patch.object(preparation, "find", return_value=self.record):
            preparation.resolve(self.second, self.plan)
        self.assertEqual(output.read_text(), f"run_id=50\nreused=true\nartifacts={preparation.index(self.record)}\n")
        output.unlink()
        with patch.dict(os.environ, environment), \
                patch.object(preparation, "find", side_effect=subprocess.CalledProcessError(1, ["gh"])):
            preparation.resolve(self.second, self.plan)
        self.assertEqual(output.read_text(), "run_id=60\nreused=false\n")

    def test_a_required_preparation_is_reused_or_refused_never_rebuilt(self):
        output = self.root / "output"
        environment = {"GITHUB_REPOSITORY": REPOSITORY, "GITHUB_RUN_ID": "60", "GITHUB_OUTPUT": str(output)}
        with patch.dict(os.environ, environment), patch.object(preparation, "find", return_value=self.record) as find:
            preparation.resolve(self.second, self.plan, 50)
        self.assertEqual(find.call_args.kwargs["run_id"], 50)
        self.assertTrue(output.read_text().startswith("run_id=50\nreused=true\n"))
        output.unlink()
        for failure in (dict(return_value=None), dict(side_effect=subprocess.CalledProcessError(1, ["gh"]))):
            with self.subTest(failure), patch.dict(os.environ, environment), \
                    patch.object(preparation, "find", **failure), self.assertRaises(Exception):
                preparation.resolve(self.second, self.plan, 50)
            self.assertFalse(output.exists())
        with patch.dict(os.environ, environment), patch.object(preparation, "find", return_value=None):
            self.assertEqual(preparation.main(["resolve", "--source-commit", self.second,
                                               "--plan", json.dumps(self.plan), "--run-id", "50"]), 1)


class LinuxCandidateTests(unittest.TestCase):
    def test_pacman_family_is_declared_without_changing_native_runner_identity(self):
        catalog = copy.deepcopy(self.catalog)
        for row in catalog["platforms"]:
            if row.get("goos") == "linux":
                row["package_extensions"] = ["deb", "rpm", "pkg.tar.zst"]
        result = matrix(catalog)
        self.assertEqual(len(result["include"]), 2)
        self.assertTrue(all(row["package_extensions"] == ["deb", "rpm", "pkg.tar.zst"] for row in result["include"]))

    def setUp(self):
        self.catalog = json.loads((ROOT / "packaging/release-platforms.json").read_text())

    def test_matrix_uses_both_catalog_architectures_and_no_other_platform(self):
        rows = matrix(self.catalog)["include"]
        self.assertEqual({row["goarch"] for row in rows}, {"amd64", "arm64"})
        self.assertTrue(all(row["goos"] == "linux" for row in rows))
        for row in rows:
            self.assertEqual(verify(self.catalog, row["updater_key"], row["runner"], row["goarch"]), row)

    def test_missing_duplicate_or_changed_native_contract_fails(self):
        for field, value in [("runner", "wrong"), ("goarch", "386"), ("artifact_arch", "armhf"),
                             ("goos", "darwin"), ("publication", "unknown"),
                             ("package_extensions", ["deb"]), ("updater_extension", "app.tar.gz")]:
            catalog = copy.deepcopy(self.catalog)
            row = next(row for row in catalog["platforms"] if row["goarch"] == "amd64")
            row[field] = value
            with self.subTest(field=field), self.assertRaises(ValueError):
                verify(catalog, "linux-x86_64", "ubuntu-24.04", "amd64")
        for rows in ([], [self.catalog["platforms"][1]] * 2):
            with self.subTest(rows=rows), self.assertRaises(ValueError):
                matrix({"schema_version": 2, "platforms": rows})

    def test_candidates_share_full_catalog_admission(self):
        malformed = []
        catalog = copy.deepcopy(self.catalog)
        catalog["schema_version"] = 2.0
        malformed.append(catalog)
        catalog = copy.deepcopy(self.catalog)
        catalog["platforms"].append(copy.deepcopy(catalog["platforms"][0]))
        malformed.append(catalog)
        for field, value in [("package_extensions", ["dmg", "dmg"]),
                             ("updater_extension", "invalid extension"),
                             ("publication", "unknown")]:
            catalog = copy.deepcopy(self.catalog)
            catalog["platforms"][0][field] = value
            malformed.append(catalog)
        catalog = copy.deepcopy(self.catalog)
        del catalog["platforms"][1]["updater_extension"]
        malformed.append(catalog)
        for catalog in malformed:
            with self.subTest(catalog=catalog):
                with self.assertRaises(ValueError):
                    matrix(catalog)
                with self.assertRaises(ValueError):
                    verify(catalog, "linux-x86_64", "ubuntu-24.04", "amd64")

    def test_runner_identity_variable_does_not_replace_the_catalog_label(self):
        command = [sys.executable, str(ROOT / "scripts/linux_release/candidates.py"),
                   "--catalog", str(ROOT / "packaging/release-platforms.json"),
                   "--platform", "linux-x86_64", "--runner-label", "ubuntu-24.04",
                   "--architecture", "amd64"]
        environment = {**os.environ, "RUNNER_NAME": "GitHub Actions 1000000000"}
        result = subprocess.run(command, env=environment, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)["runner"], "ubuntu-24.04")
        command[command.index("--runner-label") + 1] = "different-label"
        result = subprocess.run(command, env=environment, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "")

    def test_public_linux_rows_still_have_nonpublishing_candidate_builds(self):
        for row in self.catalog["platforms"]:
            if row["goos"] == "linux":
                row["publication"] = "public"
        self.assertEqual(len(matrix(self.catalog)["include"]), 2)


class WorkflowTests(unittest.TestCase):
    def workflow(self, name):
        return yaml.load((ROOT / ".github/workflows" / name).read_text(), Loader=yaml.BaseLoader)

    def test_preparation_holds_no_signing_or_publication_secret(self):
        text = (ROOT / ".github/workflows/release-prepare.yml").read_text()
        self.assertNotIn("secrets.", text)
        self.assertTrue(all("environment" not in job for job in self.workflow("release-prepare.yml")["jobs"].values()))
        callers = 0
        for path in sorted((ROOT / ".github/workflows").glob("*.yml")):
            for name, job in yaml.load(path.read_text(), Loader=yaml.BaseLoader)["jobs"].items():
                if job.get("uses") == "./.github/workflows/release-prepare.yml":
                    callers += 1
                    with self.subTest(caller=f"{path.name}:{name}"):
                        self.assertNotIn("secrets", job)
        self.assertGreaterEqual(callers, 2)

    def test_every_build_starts_together_and_the_receipt_needs_them_all(self):
        jobs = self.workflow("release-prepare.yml")["jobs"]
        builds = [name for name in jobs if name not in {"source", "receipt"}]
        self.assertEqual(sorted(builds), ["linux-packages", "macos-app", "nix-closures"])
        for name in builds:
            with self.subTest(name):
                self.assertEqual(jobs[name]["needs"], "source")
                self.assertNotIn("max-parallel", jobs[name]["strategy"])
        self.assertEqual(sorted(jobs["receipt"]["needs"]), sorted(["source", *builds]))

    def test_native_build_records_its_exact_realization_and_refuses_unexpected_substituters(self):
        job = self.workflow("release-prepare.yml")["jobs"]["nix-closures"]
        build = next(step["run"] for step in job["steps"] if step.get("name") == "Build and export the application closure")
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            program = root / "nix"
            program.write_text("""#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
output = '/nix/store/' + '1'*32 + '-painted-wolf-code-1.1.0'
derivation = '/nix/store/' + '2'*32 + '-painted-wolf-code-1.1.0.drv'
if 'config' in args:
    print(json.dumps({'substituters':{'value':[os.environ['CACHE']]},'builders':{'value':''},'require-sigs':{'value':True}}))
elif 'eval' in args:
    assert args[-1] == '.#packages.aarch64-linux.default.outPath'
    print(output)
elif 'build' in args:
    assert args[-1] == '.#packages.aarch64-linux.default'
    print(json.dumps([{'outputs':{'out':output},'drvPath':derivation}]))
elif 'log' in args:
    assert args[-4:] == ['substituters','','log',derivation]
elif 'copy' in args:
    assert args[-1] == output
else:
    raise SystemExit(1)
""")
            program.chmod(0o755)
            subprocess.run(["git", "init", "-q"], cwd=root, check=True)
            commit(root, "Prepare independent native fixture")
            env = {**os.environ, "SYSTEM":"aarch64-linux", "PATH":str(root) + os.pathsep + os.environ["PATH"],
                   "GITHUB_RUN_ID":"7", "GITHUB_RUN_ATTEMPT":"2",
                   "NIX_CONFIG":job["env"]["NIX_CONFIG"], "CACHE":"https://cache.nixos.org/", "RUNNER_TEMP":str(root)}
            subprocess.run(["bash", "-c", build], env=env, cwd=root, check=True, capture_output=True)
            record = json.loads((root / "prepared/source-build.json").read_text())
            self.assertIs(record["local_build_log"], True)
            self.assertIs(record["output_preexisting"], False)
            self.assertEqual(record["source_tree"], subprocess.check_output(["git", "rev-parse", "HEAD^{tree}"], cwd=root, text=True).strip())
            self.assertEqual((root / "prepared/outputs.txt").read_text(), record["output"] + "\n")
            refused = subprocess.run(["bash", "-c", build], env={**env, "CACHE":"https://product.invalid"},
                                     cwd=root, capture_output=True)
            self.assertNotEqual(refused.returncode, 0)

    def test_release_delivery_imports_prepared_closures_and_compiles_none(self):
        jobs = self.workflow("release-linux-delivery.yml")["jobs"]
        steps = [step for job in jobs.values() for step in job.get("steps", [])]
        self.assertFalse(any("nix build" in step.get("run", "") for step in steps))
        verify_step = next(
            step for step in steps
            if step.get("name") == "Verify both closures against the source and the receipt and import them"
        )
        script = verify_step["run"]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            bin_dir = root / "bin"
            bin_dir.mkdir()
            log = root / "calls.jsonl"
            for system in ("x86_64-linux", "aarch64-linux"):
                closure = root / "prepared" / f"prepared-nix-{system}"
                closure.mkdir(parents=True)
                (closure / "outputs.txt").write_text(f"/nix/store/{'a' * 32}-pw-{system}\n")
            fake_python = bin_dir / "python3"
            fake_python.write_text(f"""#!{sys.executable}
import json, os, sys
with open(os.environ["CALL_LOG"], "a") as stream:
    stream.write(json.dumps({{"tool": "python3", "args": sys.argv[1:]}}) + "\\n")
args = sys.argv[1:]
if os.environ.get("FAIL_SYSTEM") and os.environ["FAIL_SYSTEM"] in " ".join(args):
    raise SystemExit(1)
if os.environ.get("EXPECT_DIGESTS"):
    expected = json.loads(os.environ["EXPECT_DIGESTS"])
    name = args[args.index("--name") + 1]
    digest = args[args.index("--digest") + 1]
    if expected.get(name) != digest:
        raise SystemExit(1)
""")
            fake_python.chmod(0o755)
            fake_jq = bin_dir / "jq"
            fake_jq.write_text(f"""#!{sys.executable}
import json, sys
assert any(".[$name].digest" in arg for arg in sys.argv[1:]), sys.argv
name = sys.argv[sys.argv.index("--arg") + 2]
data = json.loads(sys.stdin.read())
print(data[name]["digest"])
""")
            fake_jq.chmod(0o755)
            fake_nix = bin_dir / "nix"
            fake_nix.write_text(f"""#!{sys.executable}
import json, os, sys
if "build" in sys.argv[1:]:
    raise SystemExit("nix build must not run during delivery")
with open(os.environ["CALL_LOG"], "a") as stream:
    stream.write(json.dumps({{"tool": "nix", "args": sys.argv[1:]}}) + "\\n")
""")
            fake_nix.chmod(0o755)
            expected_digests = {
                "prepared-nix-x86_64-linux": "sha256:" + "1" * 64,
                "prepared-nix-aarch64-linux": "sha256:" + "2" * 64,
            }
            artifacts = json.dumps({k: {"digest": v} for k, v in expected_digests.items()})
            env = {
                **os.environ,
                "PATH": str(bin_dir) + os.pathsep + os.environ["PATH"],
                "RUNNER_TEMP": str(root),
                "SOURCE_SHA": "c" * 40,
                "ARTIFACTS": artifacts,
                "EXPECT_DIGESTS": json.dumps(expected_digests),
                "CALL_LOG": str(log),
            }
            subprocess.run(["bash", "-c", script], env=env, cwd=root, check=True, capture_output=True)
            calls = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertEqual(len(calls), 4)
            for idx, system in enumerate(("x86_64-linux", "aarch64-linux")):
                verify_call, copy_call = calls[idx * 2], calls[idx * 2 + 1]
                name = f"prepared-nix-{system}"
                closure_path = str(root / "prepared" / name)
                self.assertEqual(verify_call["tool"], "python3")
                self.assertEqual(verify_call["args"][:3], ["-m", "scripts.release_preparation", "verify"])
                self.assertEqual(verify_call["args"][verify_call["args"].index("--artifact") + 1], closure_path)
                self.assertEqual(verify_call["args"][verify_call["args"].index("--name") + 1], name)
                self.assertEqual(verify_call["args"][verify_call["args"].index("--source-commit") + 1], "c" * 40)
                self.assertEqual(verify_call["args"][verify_call["args"].index("--digest") + 1], expected_digests[name])
                self.assertEqual(copy_call["tool"], "nix")
                self.assertEqual(copy_call["args"][0], "copy")
                self.assertEqual(copy_call["args"][copy_call["args"].index("--from") + 1], f"file://{closure_path}/cache")
                self.assertIn(f"/nix/store/{'a' * 32}-pw-{system}", copy_call["args"])
            log.unlink()
            wrong_artifacts = json.dumps({
                "prepared-nix-x86_64-linux": {"digest": "sha256:" + "1" * 64},
                "prepared-nix-aarch64-linux": {"digest": "sha256:" + "9" * 64},
            })
            failed = subprocess.run(["bash", "-c", script], env={**env, "ARTIFACTS": wrong_artifacts},
                                    cwd=root, capture_output=True)
            self.assertNotEqual(failed.returncode, 0)
            failed_calls = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertEqual([(c["tool"], c["args"][0]) for c in failed_calls],
                             [("python3", "-m"), ("nix", "copy"), ("python3", "-m")])


if __name__ == "__main__":
    unittest.main()
