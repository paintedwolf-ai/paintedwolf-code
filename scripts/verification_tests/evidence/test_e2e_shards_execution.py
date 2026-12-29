import importlib.util
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("e2e_shards", Path(__file__).resolve().parents[2] / "e2e/deal-test-files.py")
shards = importlib.util.module_from_spec(spec)
spec.loader.exec_module(shards)


class E2EShardsTests(unittest.TestCase):
    def test_each_file_and_its_nested_locations_belong_to_exactly_one_shard(self):
        listing = {"suites": [
            {"file": f"spec-{number}.ts", "suites": [{"specs": [{"file": f"helper-{number}.ts"}]}]}
            for number in range(7)
        ]}
        selection = shards.deal(listing, 3)
        self.assertEqual(selection[0], ["spec-0.ts", "helper-0.ts", "spec-3.ts", "helper-3.ts", "spec-6.ts", "helper-6.ts"])
        files = [file for group in selection for file in group]
        self.assertEqual(len(files), 14)
        self.assertEqual(len(set(files)), 14)
        self.assertEqual(shards.deal({"suites": list(reversed(listing['suites']))}, 3), selection)

    def test_narrow_selection_leaves_empty_shards_without_expanding_the_suite(self):
        self.assertEqual(shards.deal({"suites": [{"file": "one.ts"}]}, 3), [["one.ts"], [], []])

    def test_specs_sharing_a_location_share_a_shard(self):
        listing = {"suites": [
            {"file": "a.ts"},
            {"file": "b.ts", "suites": [{"specs": [{"file": "journey.ts"}]}]},
            {"file": "c.ts"},
            {"file": "d.ts", "specs": [{"file": "journey.ts"}]},
        ]}
        self.assertEqual(shards.deal(listing, 3), [["b.ts", "d.ts", "journey.ts"], ["a.ts"], ["c.ts"]])
        measured = {"a.ts": 50, "b.ts": 10, "c.ts": 40, "d.ts": 10}
        self.assertEqual(shards.deal(listing, 2, measured), [["a.ts"], ["c.ts", "b.ts", "d.ts", "journey.ts"]])

    def test_longest_specs_are_dealt_first_onto_the_least_loaded_shard(self):
        listing = {"suites": [{"file": name} for name in ["a.ts", "b.ts", "c.ts", "d.ts", "e.ts"]]}
        measured = {"a.ts": 10, "b.ts": 70, "c.ts": 30, "d.ts": 40, "e.ts": 20}
        self.assertEqual(shards.deal(listing, 2, measured), [["b.ts", "e.ts"], ["d.ts", "c.ts", "a.ts"]])

    def test_an_unmeasured_spec_is_weighed_at_the_median_and_still_dealt(self):
        listing = {"suites": [{"file": name} for name in ["new.ts", "slow.ts", "mid.ts", "quick.ts"]]}
        measured = {"slow.ts": 100, "mid.ts": 30, "quick.ts": 10, "deleted.ts": 500, "broken.ts": float("nan"), "zero.ts": 0}
        selection = shards.deal(listing, 2, measured)
        # The median of the usable history (10, 30, 100, 500) weighs new.ts at 65.
        self.assertEqual(selection, [["slow.ts"], ["new.ts", "mid.ts", "quick.ts"]])
        for unusable in [None, [], {"x.ts": "60"}]:
            with self.subTest(measured=unusable):
                self.assertEqual(shards.deal(listing, 2, unusable), shards.deal(listing, 2))

    def test_invalid_listings_cannot_report_partitioned_coverage(self):
        for listing, count in [
            ({"errors": [{"message": "discovery failed"}]}, 2),
            ({"suites": []}, 2),
            ({"suites": [{"file": "one.ts"}]}, 0),
        ]:
            with self.subTest(listing=listing, count=count), self.assertRaises(ValueError):
                shards.deal(listing, count)


class HostedE2EPartitionTests(unittest.TestCase):
    def test_hosted_slots_cover_the_suite_once_without_a_second_wave(self):
        import yaml
        root = Path(__file__).resolve().parents[3]
        jobs = yaml.safe_load((root / ".github/workflows/e2e-verification.yml").read_text())["jobs"]
        web = jobs["playwright-web"]
        self.assertEqual(web["strategy"]["matrix"]["shard"], [1, 2])
        run = next(step for step in web["steps"] if step.get("run") == "./task e2e:den")
        self.assertEqual(run["env"]["LYCAON_E2E_JOB_SHARD"], "${{ matrix.shard }}/2")
        self.assertEqual(web["strategy"]["max-parallel"], "${{ inputs.web-parallel }}")
        listing = {"suites": [{"file": f"spec-{i}.ts"} for i in range(25)]}

        with tempfile.TemporaryDirectory(prefix="e2e-shards-exec-") as tmp:
            work = Path(tmp)
            fixture = work / "repo"
            (fixture / "scripts" / "e2e").mkdir(parents=True)
            (fixture / "scripts" / "portable-python").mkdir(parents=True)
            (fixture / "lycaon" / "config" / "runtime" / "scanners").mkdir(parents=True)
            (fixture / "lycaon-den").mkdir(parents=True)
            shutil.copy2(root / "scripts" / "e2e-den.sh", fixture / "scripts" / "e2e-den.sh")
            shutil.copy2(root / "scripts" / "e2e" / "deal-test-files.py", fixture / "scripts" / "e2e" / "deal-test-files.py")

            log_path = work / "invocations.jsonl"
            listing_path = work / "listing.json"
            listing_path.write_text(json.dumps(listing))

            # Intercept only shard child re-invocation so the outer e2e-den.sh runs its real
            # global_shard arithmetic and deal-test-files.py partition end-to-end.
            (fixture / "scripts" / "e2e" / "env.sh").write_text(
                f'PW_ARTIFACT_ROOT="{work / "artifacts"}"\n'
                f'LYCAON_E2E_GO_CACHE_DIR="{work / "gocache"}"\n'
                'LYCAON_E2E_SIDECAR_IMAGE="fixture-sidecar"\n'
                'if [[ "${LYCAON_E2E_SHARD_CHILD:-0}" == "1" ]]; then\n'
                '  test_list=""\n'
                '  while (($# > 0)); do\n'
                '    if [[ "$1" == "--test-list" ]]; then test_list="$2"; shift 2; continue; fi\n'
                '    shift\n'
                '  done\n'
                '  python3 -c \'import json, os, pathlib, sys; '
                'files = [l.strip() for l in pathlib.Path(sys.argv[1]).read_text().splitlines() if l.strip()]; '
                'entry = {"job_shard": os.environ["LYCAON_E2E_JOB_SHARD"], '
                '"global_shard": int(os.environ["LYCAON_E2E_SHARD_NAME"]), '
                '"output_dir": os.environ["LYCAON_E2E_OUTPUT_DIR"], "files": files}; '
                'open(sys.argv[2], "a").write(json.dumps(entry) + "\\n")\' '
                f'"$test_list" "{log_path}"\n'
                '  exit 0\n'
                'fi\n'
            )
            (fixture / "scripts" / "e2e" / "docker-lib.sh").write_text("e2e_docker_available() { return 0; }\n")
            (fixture / "scripts" / "e2e-sidecar-build.sh").write_text("exit 0\n")
            (fixture / "scripts" / "portable-python" / "stage-bundled.sh").write_text("exit 0\n")
            (fixture / "lycaon" / "config" / "runtime" / "scanners" / "bundled-manifest.yaml").write_text("artifacts: []\n")

            tools = work / "bin"
            tools.mkdir()
            for name, body in (
                ("bun", "#!/bin/sh\nexit 0\n"),
                ("bunx", f'#!/bin/sh\ncat "{listing_path}"\n'),
                ("docker", '#!/bin/sh\nif [ "$1" = "info" ]; then echo x86_64; fi\nexit 0\n'),
            ):
                tool = tools / name
                tool.write_text(body)
                tool.chmod(tool.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

            base_env = {
                **os.environ,
                "PATH": f"{tools}{os.pathsep}{os.environ.get('PATH', '')}",
                "LYCAON_E2E_SHARDS": "2",
                "LYCAON_E2E_PLAYWRIGHT_READY": "1",
            }
            for job_shard in ("1/2", "2/2"):
                result = subprocess.run(
                    ["bash", str(fixture / "scripts" / "e2e-den.sh")],
                    env={**base_env, "LYCAON_E2E_JOB_SHARD": job_shard},
                    capture_output=True,
                    text=True,
                    timeout=30,
                )
                self.assertEqual(result.returncode, 0, f"job {job_shard} failed:\n{result.stderr}\n{result.stdout}")

            records = [json.loads(line) for line in log_path.read_text().splitlines() if line.strip()]
            self.assertEqual(
                sorted((r["job_shard"], r["global_shard"]) for r in records),
                [("1/2", 1), ("1/2", 2), ("2/2", 3), ("2/2", 4)],
            )
            files = [file for record in records for file in record["files"]]
            self.assertEqual(sorted(files), sorted(suite["file"] for suite in listing["suites"]))
            self.assertEqual(len(files), len(set(files)))
