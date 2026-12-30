"""Missing, failed, stale and nonnative installed evidence cannot certify Linux; the entry point
hands each lane flag to exactly one reader."""

import copy
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from linux_release import installed_results
from linux_release.campaign import guests
from linux_release.installed_cases import desktop
from linux_release.installed_cases.records import retain as retain_case_record
from linux_release.installed_results import admit, case_results
from linux_release.support_matrix import CATALOG, expand, variants

SOURCE = "a" * 40
DISPATCH = [
    ('--bootstrap-native-fixture', 'linux_release.installed_cases.native_bootstrap.main', None),
    ('--run-cases', 'linux_release.campaign.execution.main', None),
    ('--prepare-qualification', 'linux_release.campaign.qualification_producer.main', 'prepare'),
    ('--retain-qualification', 'linux_release.campaign.qualification_producer.main', 'retain'),
    ('--execute-plan', 'linux_release.campaign.guests.main', None),
    ('--diagnose-first-launch', 'linux_release.installed_cases.desktop.diagnostic_main', None),
    ('--prepare-candidate', 'linux_release.campaign.candidate_inputs.main', None),
    ('--prepare-hosted-plan', 'linux_release.hosted.plan.main', None),
    ('--hosted-runtime', 'linux_release.hosted.installed.main', None),
]


def passed_variants(environment: dict, capability: str, capabilities: set[str]) -> list[dict]:
    """Every declared variant observed exactly, one package snapshot per release."""
    result = []
    for variant in variants(environment, capability, capabilities):
        release = variant["release"]
        result.append({"id": variant["id"], "status": "passed", "observed": {
            "os_id": release["os_ids"][0], "version_id": release["version_id"],
            "snapshot": {"kind": release["snapshot_kind"], "channel": release["channel"],
                         "value": hashlib.sha256(release["id"].encode()).hexdigest()},
            "display_protocol": variant["display"]["protocol"], "scales_percent": variant["scales_percent"]}})
    return result


class LinuxInstalledResultsTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.proof = self.root / "native.txt"
        self.proof.write_text("native collector observation\n", encoding="utf-8")
        self.catalog = json.loads(CATALOG.read_text())
        environment = self.catalog["environments"][0]
        environment["architectures"] = [self.catalog["architectures"][0]["id"]]
        environment["installations"] = [self.catalog["installations"][0]["id"]]
        self.catalog["environments"] = [environment]
        self.catalog["architectures"] = self.catalog["architectures"][:1]
        self.catalog["installations"] = self.catalog["installations"][:1]
        self.catalog["capabilities"] = [next(value for value in self.catalog["capabilities"]
                                                   if value["tier"] == tier)
                                        for tier in ("installed-functional", "native-desktop",
                                                     "native-security", "native-performance")]
        for name in ("mixed_capabilities", "uniform_capabilities"):
            environment["qualification"]["scaling"][name] = [key for key in environment["qualification"]["scaling"][name]
                                                               if key in {item["id"] for item in self.catalog["capabilities"]}]
        artifact = {"id": "candidate", "installation": environment["installations"][0],
                    "architecture": environment["architectures"][0], "source_commit": SOURCE,
                    "identity": {"kind": "file", "sha256": "b" * 64}}
        self.final = {"format_version": 1, "source_commit": SOURCE, "artifacts": [artifact]}
        self.campaign = {**copy.deepcopy(self.final), "results": []}
        capabilities = {item["id"] for item in self.catalog["capabilities"]}
        for row in expand(self.catalog):
            row_variants = passed_variants(environment, row["capability"], capabilities)
            row_cases = []
            for case in row["cases"]:
                case_evidence = []
                for idx, variant in enumerate(row_variants):
                    target_id = f"target-{idx}"
                    target_exec = {
                        "format_version": 1,
                        "execution_nonce": f"{idx:032x}",
                        "source_commit": SOURCE,
                        "driver_tree": "d" * 40,
                        "artifact_id": "candidate",
                        "environment_id": row["environment"],
                        "variant_id": variant["id"],
                    }
                    trel = f"{target_id}/execution.json"
                    tpath = self.root / trel
                    tpath.parent.mkdir(parents=True, exist_ok=True)
                    traw = (json.dumps(target_exec, sort_keys=True) + "\n").encode()
                    tpath.write_bytes(traw)
                    case_evidence.append({"path": trel, "sha256": hashlib.sha256(traw).hexdigest()})
                    journal = {
                        "format_version": 1,
                        "source_commit": SOURCE,
                        "artifact": copy.deepcopy(artifact),
                        "environment_id": row["environment"],
                        "variant_id": variant["id"],
                        "capability": row["capability"],
                        "case": case,
                        "status": "passed",
                        "observations": {},
                    }
                    rel = f"{target_id}/{row['capability']}/{case}/execution.json"
                    jpath = self.root / rel
                    jpath.parent.mkdir(parents=True, exist_ok=True)
                    raw = (json.dumps(journal, sort_keys=True) + "\n").encode()
                    jpath.write_bytes(raw)
                    case_evidence.append({"path": rel, "sha256": hashlib.sha256(raw).hexdigest()})
                row_cases.append({"id": case, "status": "passed", "evidence": case_evidence})
            self.campaign["results"].append({
                "row_id": row["id"], "source_commit": SOURCE, "artifact_id": "candidate",
                "tier": row["tier"], "execution": "native", "status": "passed",
                "environment_facts": {key: "recorded fixture fact"
                                      for key in self.catalog["recorded_environment_facts"]},
                "cases": row_cases,
                "variants": row_variants,
            })

    def report(self):
        return admit(self.catalog, self.campaign, self.final, SOURCE, self.root)

    def test_complete_campaign_retains_native_checklist_and_all_case_identities(self):
        result = self.report()
        self.assertTrue(result["accepted"])
        self.assertEqual(len(result["rows"]), 4)
        self.assertEqual(len(result["manual_checklist"]), 3)
        self.assertTrue(all(row["status"] == "passed" for row in result["rows"]))

    def test_required_missing_failed_skipped_and_unverified_results_never_pass(self):
        original = copy.deepcopy(self.campaign)
        for status in ("failed", "skipped", "unverified"):
            self.campaign = copy.deepcopy(original)
            self.campaign["results"][0]["cases"][0]["status"] = status
            result = self.report()
            self.assertFalse(result["accepted"])
            expected = "failed" if status == "failed" else "unverified"
            self.assertEqual(result["rows"][0]["status"], expected)
        self.campaign = copy.deepcopy(original)
        self.campaign["results"].pop()
        self.assertFalse(self.report()["accepted"])
        self.campaign = copy.deepcopy(original)
        self.campaign["results"][0]["cases"].pop()
        self.assertFalse(self.report()["accepted"])

    def test_each_declared_variant_must_pass_on_its_own_release(self):
        original = copy.deepcopy(self.campaign)
        row = self.campaign["results"][1]
        self.assertGreater(len(row["variants"]), 1)
        row["variants"].pop()
        result = self.report()
        self.assertFalse(result["accepted"])
        self.assertEqual(result["rows"][1]["status"], "unverified")
        self.assertTrue(any(error.endswith(": missing") for error in result["rows"][1]["errors"]))
        self.campaign = copy.deepcopy(original)
        self.campaign["results"][1]["variants"][0]["observed"]["version_id"] = "26.04"
        result = self.report()
        self.assertFalse(result["accepted"])
        self.assertEqual(result["rows"][1]["status"], "unverified")
        self.campaign = copy.deepcopy(original)
        self.campaign["results"][1]["variants"][0]["status"] = "failed"
        self.assertEqual(self.report()["rows"][1]["status"], "failed")
        self.campaign = copy.deepcopy(original)
        self.campaign["results"][1]["variants"].append(copy.deepcopy(self.campaign["results"][1]["variants"][0]))
        with self.assertRaises(ValueError):
            self.report()

    def test_emulation_only_satisfies_declared_functional_cases(self):
        functional = next(row for row in self.campaign["results"] if row["tier"] == "installed-functional")
        functional["execution"] = "emulated"
        self.assertTrue(self.report()["accepted"])
        for row in self.campaign["results"]:
            if row["tier"] == "installed-functional":
                continue
            row["execution"] = "emulated"
            self.assertFalse(self.report()["accepted"])
            row["execution"] = "native"

    def test_exact_source_final_bytes_and_artifact_coverage_are_required(self):
        original = copy.deepcopy(self.campaign)
        self.campaign["results"][0]["source_commit"] = "c" * 40
        self.assertFalse(self.report()["accepted"])
        self.campaign = copy.deepcopy(original)
        self.campaign["artifacts"][0]["identity"]["sha256"] = "d" * 64
        with self.assertRaises(ValueError):
            self.report()
        self.campaign = copy.deepcopy(original)
        self.campaign["source_commit"] = "c" * 40
        with self.assertRaises(ValueError):
            self.report()
        self.campaign = copy.deepcopy(original)
        extra = {**copy.deepcopy(self.final["artifacts"][0]), "id": "other-final-package"}
        self.final["artifacts"].append(extra)
        self.campaign["artifacts"].append(extra)
        self.assertFalse(self.report()["accepted"])

    def test_rebuilt_artifact_cannot_reuse_old_execution_journal_and_requires_planned_variants(self):
        row_meta = expand(self.catalog)[0]
        case_id = row_meta["cases"][0]
        cap = row_meta["capability"]
        env_id = row_meta["environment"]
        planned_variants = [v["id"] for v in variants(
            self.catalog["environments"][0], cap, {c["id"] for c in self.catalog["capabilities"]}
        )]

        # 1. Rebuilt artifact with different sha256 (same artifact id & source commit) must be rejected.
        stale_artifact = copy.deepcopy(self.final["artifacts"][0])
        stale_artifact["identity"]["sha256"] = "e" * 64
        stale_journal = {
            "format_version": 1,
            "source_commit": SOURCE,
            "artifact": stale_artifact,
            "environment_id": env_id,
            "variant_id": planned_variants[0],
            "capability": cap,
            "case": case_id,
            "status": "passed",
            "observations": {},
        }
        journal_path = self.root / cap / case_id / "execution.json"
        journal_path.parent.mkdir(parents=True, exist_ok=True)
        raw = (json.dumps(stale_journal, sort_keys=True) + "\n").encode()
        journal_path.write_bytes(raw)

        original = copy.deepcopy(self.campaign)
        self.campaign["results"][0]["cases"][0]["evidence"] = [
            {"path": f"{cap}/{case_id}/execution.json", "sha256": hashlib.sha256(raw).hexdigest()}
        ]
        result = self.report()
        self.assertFalse(
            result["accepted"],
            "rebuilt artifact with different sha256 must not be admitted with an old execution.json",
        )
        self.assertTrue(
            any("artifact" in err for err in result["rows"][0]["errors"]),
            f"expected artifact mismatch error, got {result['rows'][0]['errors']}",
        )

        # 2. Missing a planned variant's execution.json must be rejected.
        self.campaign = copy.deepcopy(original)
        self.assertGreater(len(self.campaign["results"][1]["cases"][0]["evidence"]), 1)
        self.campaign["results"][1]["cases"][0]["evidence"].pop()
        result_missing = self.report()
        self.assertFalse(result_missing["accepted"])
        self.assertTrue(
            any("planned variants" in err for err in result_missing["rows"][1]["errors"]),
            f"expected missing planned variant error, got {result_missing['rows'][1]['errors']}",
        )

        # 3. A failed per-record execution.json cannot be masked by a passed case status.
        self.campaign = copy.deepcopy(original)
        failed_journal = copy.deepcopy(stale_journal)
        failed_journal["artifact"] = copy.deepcopy(self.final["artifacts"][0])
        failed_journal["status"] = "failed"
        failed_target_path = self.root / "failed-rec" / "execution.json"
        failed_target_path.parent.mkdir(parents=True, exist_ok=True)
        raw_target = (json.dumps({
            "format_version": 1,
            "execution_nonce": "f" * 32,
            "source_commit": SOURCE,
            "driver_tree": "d" * 40,
            "artifact_id": "candidate",
            "environment_id": env_id,
            "variant_id": planned_variants[0],
        }, sort_keys=True) + "\n").encode()
        failed_target_path.write_bytes(raw_target)
        failed_path = self.root / "failed-rec" / cap / case_id / "execution.json"
        failed_path.parent.mkdir(parents=True, exist_ok=True)
        raw_fail = (json.dumps(failed_journal, sort_keys=True) + "\n").encode()
        failed_path.write_bytes(raw_fail)
        self.campaign["results"][0]["cases"][0]["evidence"] = [
            {"path": "failed-rec/execution.json", "sha256": hashlib.sha256(raw_target).hexdigest()},
            {"path": f"failed-rec/{cap}/{case_id}/execution.json", "sha256": hashlib.sha256(raw_fail).hexdigest()},
        ]
        result_failed = self.report()
        self.assertFalse(result_failed["accepted"])
        self.assertEqual(result_failed["rows"][0]["status"], "failed")

    def test_native_first_launch_round_trip_through_guests_merge_and_admission_mutations(self):
        catalog = json.loads(CATALOG.read_text())
        environment = copy.deepcopy(catalog["environments"][0])
        environment["architectures"] = [catalog["architectures"][0]["id"]]
        environment["installations"] = [catalog["installations"][0]["id"]]
        environment["qualification"]["scaling"]["uniform_percent"] = [100, 150]
        environment["qualification"]["scaling"]["uniform_capabilities"] = ["installation"]
        environment["qualification"]["scaling"]["mixed_capabilities"] = []
        install_cap = copy.deepcopy(next(c for c in catalog["capabilities"] if c["id"] == "installation"))
        install_cap["cases"] = ["clean-install-and-launch"]
        catalog["environments"] = [environment]
        catalog["architectures"] = catalog["architectures"][:1]
        catalog["installations"] = catalog["installations"][:1]
        catalog["capabilities"] = [install_cap]

        artifact = {
            "id": "candidate",
            "installation": environment["installations"][0],
            "architecture": environment["architectures"][0],
            "source_commit": SOURCE,
            "identity": {"kind": "file", "sha256": "b" * 64},
        }
        final = {"format_version": 1, "source_commit": SOURCE, "artifacts": [artifact]}
        planned = variants(environment, "installation", {"installation"})
        self.assertEqual(len(planned), 2)
        row_meta = expand(catalog)[0]
        tree = "d" * 40
        nonces = ["1" * 32, "2" * 32]

        targets = []
        for idx, variant in enumerate(planned):
            release = variant["release"]
            targets.append({
                "id": f"guest-{idx}",
                "host": "127.0.0.1",
                "port": 2200 + idx,
                "user": "tester",
                "identity_file": "/private/key",
                "known_hosts": "/private/known",
                "checkout": "/controller",
                "runtime_bin_dirs": ["/runtime/bin"],
                "artifact_id": "candidate",
                "environment_id": environment["id"],
                "final_artifacts": "/final.json",
                "file_root": "/packages",
                "install_root": "/opt/painted-wolf-code",
                "output": f"/fresh/output-{idx}",
                "nix_program": None,
                "case_inputs": None,
                "variant_id": variant["id"],
                "snapshot": {
                    "kind": release["snapshot_kind"],
                    "channel": release["channel"],
                    "value": hashlib.sha256(f"{release['id']}-{idx}".encode()).hexdigest(),
                },
                "input_adapter": None,
            })

        def fake_run_guest(target: dict, source: str, driver_tree: str, output: Path) -> Path:
            idx = int(target["id"].split("-")[1])
            variant = planned[idx]
            target_dir = output / target["id"]
            target_dir.mkdir(mode=0o700)
            leaf = target_dir / "leaf"
            evidence_dir = leaf / "evidence"
            evidence_dir.mkdir(parents=True)

            pre_binding = {"source_commit": source, "artifact": copy.deepcopy(artifact)}
            pre_obs = {
                "operation": "fresh-install",
                "expected_absent": True,
                "installed": True,
                "recovery_required": False,
                "output_limit": False,
                "profile_absent": True,
                "webview_profile_absent": True,
            }
            pre_result = retain_case_record(
                pre_binding, "installation", "preinstallation-transaction", evidence_dir, "passed", pre_obs,
                {"installer": b"bounded installer output"},
            )
            pre_tx = {
                "format_version": 1,
                "status": "passed",
                "source_commit": source,
                "artifact_id": artifact["id"],
                "evidence": pre_result["evidence"],
                "observations": pre_obs,
            }

            binding = {
                "source_commit": source,
                "artifact": copy.deepcopy(artifact),
                "execution_nonce": nonces[idx],
                "environment_id": target["environment_id"],
                "variant_id": target["variant_id"],
                "installation_transaction": pre_tx,
            }
            app = MagicMock()
            app.__enter__.return_value = app
            app.observations = {"capture_complete": True, "output_limit": False}
            app.request.return_value = {"status": 200}
            app.streams.return_value = {"app-stdout": b"first launch ok"}
            interactive = {
                "visible": True,
                "sensitive": True,
                "defunct": False,
                "normal_actionable_control": True,
            }
            with patch.object(desktop, "InstalledApp", return_value=app), \
                    patch.object(desktop, "interactive_window", return_value=interactive):
                first = desktop.prepare_first_launch(binding, evidence_dir)
            self.assertEqual(first["status"], "passed")
            binding["first_launch_transaction"] = first
            with patch.object(desktop, "InstalledApp", side_effect=AssertionError("must not relaunch")):
                case_result = desktop.execute(binding, "installation", "clean-install-and-launch", evidence_dir)
            self.assertEqual(case_result["status"], "passed")

            release = variant["release"]
            variant_result = {
                "id": variant["id"],
                "status": "passed",
                "observed": {
                    "os_id": release["os_ids"][0],
                    "version_id": release["version_id"],
                    "snapshot": target["snapshot"],
                    "display_protocol": variant["display"]["protocol"],
                    "scales_percent": variant["scales_percent"],
                },
            }
            facts = {key: f"fact-{idx}" for key in catalog["recorded_environment_facts"]}
            leaf_campaign = {
                "format_version": 1,
                "source_commit": source,
                "artifacts": final["artifacts"],
                "results": [{
                    "row_id": row_meta["id"],
                    "source_commit": source,
                    "artifact_id": "candidate",
                    "tier": row_meta["tier"],
                    "execution": "native",
                    "status": "passed",
                    "environment_facts": facts,
                    "cases": [case_result],
                    "variants": [variant_result],
                }],
            }
            execution_doc = {
                "format_version": 1,
                "execution_nonce": nonces[idx],
                "source_commit": source,
                "driver_tree": driver_tree,
                "artifact_id": "candidate",
                "environment_id": target["environment_id"],
                "variant_id": target["variant_id"],
            }
            variant_doc = {
                "format_version": 1,
                "variant": variant,
                "snapshot": target["snapshot"],
                "monitors": {"scales_percent": variant["scales_percent"]},
                "factory": None,
            }
            (leaf / "campaign.json").write_text(json.dumps(leaf_campaign, sort_keys=True) + "\n")
            (leaf / "environment-facts.json").write_text(json.dumps(facts, sort_keys=True) + "\n")
            (leaf / "variant.json").write_text(json.dumps(variant_doc, sort_keys=True) + "\n")
            (leaf / "execution.json").write_text(json.dumps(execution_doc, sort_keys=True) + "\n")
            (target_dir / "execution-request.json").write_text(json.dumps(execution_doc, sort_keys=True) + "\n")
            return leaf

        plan = {
            "format_version": guests.PLAN_FORMAT_VERSION,
            "source_commit": SOURCE,
            "driver_tree": tree,
            "targets": targets,
        }
        output = self.root / "merged-round-trip"
        with patch.object(guests, "run_guest", side_effect=fake_run_guest):
            merged_report = guests.execute(plan, final, catalog, output)
        self.assertTrue(merged_report["accepted"], merged_report)

        merged_campaign = json.loads((output / "campaign.json").read_text())
        merged_root = output / "evidence"

        def check_mutated_journal(rel_path: str, mutate, expected_reason: str) -> None:
            mutated = copy.deepcopy(merged_campaign)
            target_file = merged_root / rel_path
            original_bytes = target_file.read_bytes()
            try:
                doc = json.loads(original_bytes)
                mutate(doc)
                raw = (json.dumps(doc, indent=2, sort_keys=True) + "\n").encode()
                target_file.write_bytes(raw)
                for rec in mutated["results"][0]["cases"][0]["evidence"]:
                    if rec["path"] == rel_path:
                        rec["sha256"] = hashlib.sha256(raw).hexdigest()
                res = admit(catalog, mutated, final, SOURCE, merged_root)
                self.assertFalse(res["accepted"], expected_reason)
                row_errs = res["rows"][0]["errors"]
                self.assertTrue(
                    any(expected_reason in err for err in row_errs),
                    f"expected {expected_reason!r} in {row_errs}",
                )
            finally:
                target_file.write_bytes(original_bytes)

        # 1. Remove one variant's bound case journal -> refused with missing planned variants reason.
        without_one = copy.deepcopy(merged_campaign)
        without_one["results"][0]["cases"][0]["evidence"] = [
            rec for rec in without_one["results"][0]["cases"][0]["evidence"]
            if rec["path"] != "guest-1/installation/clean-install-and-launch/execution.json"
        ]
        res_missing = admit(catalog, without_one, final, SOURCE, merged_root)
        self.assertFalse(res_missing["accepted"])
        self.assertTrue(
            any("missing bound execution.json evidence for planned variants" in err for err in res_missing["rows"][0]["errors"]),
            res_missing["rows"][0]["errors"],
        )

        # 2. Change artifact checksum in one case journal -> refused with artifact mismatch reason.
        check_mutated_journal(
            "guest-0/installation/clean-install-and-launch/execution.json",
            lambda d: d["artifact"]["identity"].update(sha256="e" * 64),
            "artifact record/checksum differs from final artifact",
        )

        # 3. Change environment_id in one case journal -> refused with environment mismatch reason.
        check_mutated_journal(
            "guest-0/installation/clean-install-and-launch/execution.json",
            lambda d: d.update(environment_id="other-environment"),
            "environment_id differs from row environment",
        )

        # 4. Change artifact checksum and environment_id in the first-launch journal -> refused each time.
        check_mutated_journal(
            "guest-0/installation/first-launch-transaction/execution.json",
            lambda d: d["artifact"]["identity"].update(sha256="e" * 64),
            "artifact record/checksum differs from final artifact",
        )
        check_mutated_journal(
            "guest-0/installation/first-launch-transaction/execution.json",
            lambda d: d.update(environment_id="other-environment"),
            "environment_id differs from row environment",
        )

        # 5. Missing guest target records (execution.json / variant.json / execution-request.json) -> refused.
        without_target_records = copy.deepcopy(merged_campaign)
        without_target_records["results"][0]["cases"][0]["evidence"] = [
            rec for rec in without_target_records["results"][0]["cases"][0]["evidence"]
            if rec["path"] not in {
                "guest-0/execution.json",
                "guest-0/variant.json",
                "guest-0/execution-request.json",
            }
        ]
        res_missing_target = admit(catalog, without_target_records, final, SOURCE, merged_root)
        self.assertFalse(res_missing_target["accepted"])
        self.assertTrue(
            any("missing its target" in err for err in res_missing_target["rows"][0]["errors"]),
            res_missing_target["rows"][0]["errors"],
        )

        # 6. Guest target record naming another variant -> refused with conflicting / target variant reason.
        check_mutated_journal(
            "guest-0/execution.json",
            lambda d: d.update(variant_id=planned[1]["id"]),
            "conflicting variants",
        )

        # 7. Swap variant_id across target folders -> journal under target folder must name that target's variant.
        swapped = copy.deepcopy(merged_campaign)
        g0_rel = "guest-0/installation/clean-install-and-launch/execution.json"
        g1_rel = "guest-1/installation/clean-install-and-launch/execution.json"
        g0_orig = (merged_root / g0_rel).read_bytes()
        g1_orig = (merged_root / g1_rel).read_bytes()
        try:
            g0_doc, g1_doc = json.loads(g0_orig), json.loads(g1_orig)
            g0_doc["variant_id"], g1_doc["variant_id"] = g1_doc["variant_id"], g0_doc["variant_id"]
            for rel, doc in ((g0_rel, g0_doc), (g1_rel, g1_doc)):
                raw = (json.dumps(doc, indent=2, sort_keys=True) + "\n").encode()
                (merged_root / rel).write_bytes(raw)
                for rec in swapped["results"][0]["cases"][0]["evidence"]:
                    if rec["path"] == rel:
                        rec["sha256"] = hashlib.sha256(raw).hexdigest()
            res_swapped = admit(catalog, swapped, final, SOURCE, merged_root)
            self.assertFalse(res_swapped["accepted"])
            self.assertTrue(
                any("instead of target variant" in err for err in res_swapped["rows"][0]["errors"]),
                res_swapped["rows"][0]["errors"],
            )
        finally:
            (merged_root / g0_rel).write_bytes(g0_orig)
            (merged_root / g1_rel).write_bytes(g1_orig)

        # 8. Empty planned variants / empty plan must be refused.
        empty_errors, _ = case_results(
            merged_campaign["results"][0]["cases"],
            ["clean-install-and-launch"],
            merged_root,
            source_commit=SOURCE,
            artifact=artifact,
            environment_id=environment["id"],
            planned_variants=set(),
            capability="installation",
        )
        self.assertTrue(
            any("empty planned variants" in err for err in empty_errors),
            empty_errors,
        )
        empty_catalog = copy.deepcopy(catalog)
        empty_catalog["capabilities"] = []
        with self.assertRaises(ValueError):
            admit(empty_catalog, merged_campaign, final, SOURCE, merged_root)

    def test_unknown_duplicate_missing_or_mismatched_fields_refuse(self):
        original = copy.deepcopy(self.campaign)
        mutations = [
            lambda c: c["results"].append(copy.deepcopy(c["results"][0])),
            lambda c: c["results"][0].update(row_id="unknown"),
            lambda c: c["results"][0].update(artifact_id="unknown"),
            lambda c: c["results"][0].update(environment_facts={}),
            lambda c: c["results"][0].update(status="available"),
            lambda c: c["results"][0].update(extra="ignored"),
            lambda c: c["results"][0].pop("variants"),
            lambda c: c["results"][0]["variants"][0].update(extra=None),
            lambda c: c["results"][0]["variants"][0]["observed"].pop("version_id"),
            lambda c: c["results"][0]["variants"][0]["observed"]["snapshot"].pop("channel"),
            lambda c: c["artifacts"][0].update(publication_authority=True),
            lambda c: c.update(qualification_authority=True),
            lambda c: c["results"][0]["cases"][0].update(evidence=[]),
            lambda c: c["results"][0]["cases"].append(copy.deepcopy(c["results"][0]["cases"][0])),
            lambda c: c.update(format_version=True),
        ]
        for mutation in mutations:
            self.campaign = copy.deepcopy(original)
            mutation(self.campaign)
            with self.subTest(mutation=mutation), self.assertRaises(ValueError):
                self.report()
        self.campaign = copy.deepcopy(original)
        self.campaign["results"][0]["tier"] = "native-security"
        self.assertFalse(self.report()["accepted"])

    def test_retained_bytes_and_directory_boundary_are_verified(self):
        record = self.campaign["results"][0]["cases"][0]["evidence"][0]
        original_bytes = (self.root / record["path"]).read_bytes()
        (self.root / record["path"]).write_text("changed\n", encoding="utf-8")
        with self.assertRaises(ValueError):
            self.report()
        for path in ("../outside", "/absolute/path"):
            record["path"] = path
            with self.assertRaises(ValueError):
                self.report()
        with tempfile.TemporaryDirectory() as outside_dir:
            outside = Path(outside_dir) / "matching-evidence.json"
            outside.write_bytes(original_bytes)
            record["path"] = "escape"
            (self.root / "escape").symlink_to(outside)
            with self.assertRaisesRegex(ValueError, "escapes"):
                self.report()

    def test_nix_closure_binds_store_nar_and_lock_identity(self):
        identity = {"kind": "nix-closure", "sha256": "e" * 64,
                    "store_path": "/nix/store/" + "f" * 32 + "-painted-wolf-code",
                    "lock_sha256": "1" * 64}
        self.final["artifacts"][0]["identity"] = identity
        self.campaign["artifacts"][0]["identity"] = copy.deepcopy(identity)
        for row in self.campaign["results"]:
            for case in row["cases"]:
                for record in case["evidence"]:
                    if len(Path(record["path"]).parts) == 2:
                        continue
                    jpath = self.root / record["path"]
                    journal = json.loads(jpath.read_text(encoding="utf-8"))
                    journal["artifact"]["identity"] = copy.deepcopy(identity)
                    raw = (json.dumps(journal, sort_keys=True) + "\n").encode()
                    jpath.write_bytes(raw)
                    record["sha256"] = hashlib.sha256(raw).hexdigest()
        self.assertTrue(self.report()["accepted"])
        self.campaign["artifacts"][0]["identity"].pop("lock_sha256")
        with self.assertRaises(ValueError):
            self.report()

    def test_command_emits_machine_readable_failure_for_injected_native_failure(self):
        self.campaign["results"][1]["cases"][0]["status"] = "failed"
        for name, value in (("catalog", self.catalog), ("campaign", self.campaign), ("artifacts", self.final)):
            (self.root / (name + ".json")).write_text(json.dumps(value))
        command = [sys.executable, "-m", "scripts.linux_release.installed_results",
                   "--catalog", str(self.root / "catalog.json"),
                   "--campaign", str(self.root / "campaign.json"),
                   "--final-artifacts", str(self.root / "artifacts.json"),
                   "--source-commit", SOURCE, "--evidence-root", str(self.root)]
        result = subprocess.run(command, cwd=Path(__file__).resolve().parents[4],
                                text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        report = json.loads(result.stdout)
        self.assertFalse(report["accepted"])
        self.assertTrue(any(row["status"] == "failed" for row in report["rows"]))

    def test_cli_retains_failed_checklist_and_never_replaces_inputs_or_reports(self):
        self.campaign["results"].pop()
        for name, value in (("catalog", self.catalog), ("campaign", self.campaign), ("artifacts", self.final)):
            (self.root / (name + ".json")).write_text(json.dumps(value))
        command = [sys.executable, "-m", "scripts.linux_release.installed_results",
                   "--catalog", str(self.root / "catalog.json"),
                   "--campaign", str(self.root / "campaign.json"),
                   "--final-artifacts", str(self.root / "artifacts.json"),
                   "--source-commit", SOURCE, "--evidence-root", str(self.root), "--report"]
        cwd = Path(__file__).resolve().parents[4]
        with tempfile.TemporaryDirectory() as output_directory:
            output = Path(output_directory) / "report.json"
            result = subprocess.run(command + [str(output)], cwd=cwd, text=True, capture_output=True)
            self.assertEqual(result.returncode, 1, result.stderr)
            retained = output.read_bytes()
            self.assertEqual(json.loads(retained), json.loads(result.stdout))
            self.assertFalse(json.loads(retained)["accepted"])
            self.assertTrue(json.loads(retained)["manual_checklist"])
            repeated = subprocess.run(command + [str(output)], cwd=cwd, text=True, capture_output=True)
            self.assertNotEqual(repeated.returncode, 0)
            self.assertEqual(output.read_bytes(), retained)
        before = self.proof.read_bytes()
        refused = subprocess.run(command + [str(self.proof)], cwd=cwd, text=True, capture_output=True)
        self.assertNotEqual(refused.returncode, 0)
        self.assertEqual(self.proof.read_bytes(), before)


class InstalledResultsDispatchTests(unittest.TestCase):
    def test_each_lane_flag_reaches_its_owner_with_the_remaining_arguments(self):
        for flag, owner, subcommand in DISPATCH:
            with self.subTest(flag=flag), patch(owner, return_value=7) as lane, \
                    patch.object(installed_results.sys, 'argv', ['installed_results', flag, '--alpha', 'one']):
                self.assertEqual(installed_results.main(), 7)
            expected = ['--alpha', 'one'] if subcommand is None else [subcommand, '--alpha', 'one']
            lane.assert_called_once_with(expected)

    def test_lane_flags_never_reach_the_admission_parser(self):
        for flag, owner, _ in DISPATCH:
            with self.subTest(flag=flag), patch(owner, return_value=0), \
                    patch.object(installed_results.sys, 'argv', ['installed_results', flag]), \
                    patch.object(installed_results.argparse, 'ArgumentParser') as parser:
                installed_results.main()
            parser.assert_not_called()
