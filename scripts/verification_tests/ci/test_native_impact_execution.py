"""Native admission preserves callers, contracts, and conservative fallback."""
import json
import unittest
from unittest.mock import patch

import verification_plan
from ci_policy import hosted_plan, impact
from ci_policy.native_impact import dependencies


class NativeImpactTests(unittest.TestCase):
    def areas(self, *paths):
        full, reasons = impact.broad_scope(paths)
        return impact.change_areas(dict(full=full, paths=list(paths), reasons=reasons))

    def test_native_source_selects_its_dependencies_and_the_repository_baseline(self):
        cases = {
            "lycaon-den/src-tauri/src/lib.rs": "shell-native",
            "lycaon-den/src-tauri/src/update_service/installer/macos.rs": "updater-native",
            "lycaon/internal/decide/native/src/main.rs": "decide-native",
            "lycaon/internal/documentcore/native/src/main.rs": "documentcore-native",
        }
        for path, area in cases.items():
            with self.subTest(path=path):
                self.assertEqual(impact.broad_scope([path]), (False, []))
                self.assertEqual(self.areas(path), {"always", area})
                self.assertTrue(hosted_plan.lanes_of(hosted_plan.lanes(), {area}))

    def test_darwin_consumers_schedule_the_native_lane(self):
        recipes = verification_plan.catalog()["go"]
        lanes = hosted_plan.lanes()
        module = impact.ROOT / "lycaon"
        for owner in ("llm/providers/nativegen", "sourcecatalog"):
            tests = list((module / "internal" / owner).rglob("*_darwin_test.go"))
            self.assertTrue(tests, owner)
            for package in {test.parent for test in tests}:
                target = "./" + package.relative_to(module).as_posix()
                # Changing any implementation or test sibling must select a
                # native runner that actually includes this Go package.
                for source in package.glob("*.go"):
                    path = source.relative_to(impact.ROOT).as_posix()
                    with self.subTest(path=path):
                        selected = hosted_plan.lanes_of(lanes, self.areas(path))
                        self.assertTrue(any(
                            target in recipes.get(task, {}).get("packages", ())
                            for name in selected
                            if lanes[name].get("platform") == "macos"
                            and set(lanes[name].get("profiles", ())) & {"fast", "integration"}
                            for task in lanes[name]["targets"]
                        ), (target, selected))

    def test_manifests_fixtures_build_policy_and_unknown_rust_stay_broad(self):
        for path in ["lycaon-den/src-tauri/Cargo.toml", "lycaon-den/src-tauri/Cargo.lock",
                     "lycaon-den/src-tauri/build.rs", "lycaon-den/src-tauri/tests/fixture.rs",
                     "lycaon/internal/decide/native/Cargo.toml", "lycaon/internal/documentcore/native/Cargo.lock",
                     "lycaon/internal/decide/native/src/weights.bin", "new/native/src/lib.rs",
                     "packaging/native/manifest.json", "scripts/build-decide.sh"]:
            with self.subTest(path=path):
                self.assertIsNone(dependencies(path))
                self.assertTrue(impact.broad_scope([path])[0])
                self.assertLessEqual({"always", "confinement"}, self.areas(path))

    def test_mixed_changes_union_native_go_and_den_obligations(self):
        areas = self.areas("lycaon/internal/decide/native/src/main.rs", "lycaon/internal/a/a.go",
                           "lycaon-den/src/index.tsx")
        self.assertEqual(areas, {"always", "decide-native", "go", "den"})
        self.assertIn("confinement", self.areas("lycaon/internal/exec/supervisor_linux.go",
                                                "lycaon/internal/documentcore/native/src/main.rs"))

    def graph(self):
        module = "github.com/lycaon/lycaon/"
        edges = {
            "internal/decide/bialy": [], "internal/documentcore": [],
            "internal/consumer": ["internal/decide/bialy"],
            "internal/testconsumer": ["internal/consumer"], "internal/unrelated": [],
            "test/contract/authority": [], "test/smoke": [],
        }
        return "\n".join(json.dumps({"ImportPath": module + directory,
                                     "Dir": str(impact.ROOT / "lycaon" / directory),
                                     "TestImports": [module + dependency for dependency in dependencies]})
                         for directory, dependencies in edges.items())

    def test_decision_source_uses_rust_tests_without_claiming_go_binary_coverage(self):
        result = impact.subprocess.CompletedProcess([], 0, stdout=self.graph())
        scope = dict(full=False, paths=["lycaon/internal/decide/native/src/model.rs"])
        with patch.object(impact.subprocess, "run", return_value=result):
            self.assertEqual(impact.go_scope(scope), ["./test/contract/authority", "./test/smoke"])

    def test_document_core_selects_its_go_dependencies_without_unrelated_packages(self):
        result = impact.subprocess.CompletedProcess([], 0, stdout=self.graph())
        with patch.object(impact.subprocess, "run", return_value=result):
            self.assertEqual(impact.go_scope(dict(full=False, paths=[
                "lycaon/internal/documentcore/native/src/main.rs"])),
                ["./internal/documentcore", "./test/contract/authority", "./test/smoke"])

    def test_unresolved_native_dependencies_or_graph_runs_the_full_go_recipe(self):
        for output, code in [("", 0), (self.graph(), 1), (self.graph().replace("internal/documentcore", "internal/missing"), 0)]:
            with self.subTest(output=output[:30], code=code), patch.object(
                    impact.subprocess, "run", return_value=impact.subprocess.CompletedProcess([], code, stdout=output)):
                self.assertIsNone(impact.go_scope(dict(full=False, paths=[
                    "lycaon/internal/documentcore/native/src/main.rs"])))

    def test_tauri_source_keeps_contracts_and_smoke_without_seeding_go(self):
        result = impact.subprocess.CompletedProcess([], 0, stdout=self.graph())
        with patch.object(impact.subprocess, "run", return_value=result):
            self.assertEqual(impact.go_scope(dict(full=False, paths=["lycaon-den/src-tauri/src/lib.rs"])),
                             ["./test/contract/authority", "./test/smoke"])
