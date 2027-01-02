from pathlib import Path
import tempfile
import unittest

import verification_plan as planning
from verification_lifecycle.go_tiers import excluded_tier_tests, exclusion_notice, tier_tags
from verification_plan import flag_tags


class TierExclusionTests(unittest.TestCase):
    def write(self, root, name, header):
        path = Path(root) / name
        path.write_text(f"{header}\n\npackage api\n")
        return name

    def test_a_stage_without_a_tier_tag_reports_the_tests_it_skips(self):
        with tempfile.TemporaryDirectory() as root:
            ignored = [
                self.write(root, "git_integration_test.go", "//go:build integration"),
                self.write(root, "store_stress_test.go", "//go:build stress && !race"),
                self.write(root, "path_windows_test.go", "//go:build windows"),
                self.write(root, "helper_windows.go", "//go:build windows"),
            ]
            records = [{"ImportPath": "example/api", "Dir": root, "IgnoredGoFiles": ignored},
                       {"ImportPath": "example/clean", "Dir": root, "IgnoredGoFiles": []}]
            tiers = {"integration": ["test:integration"], "stress": ["test:stress"]}

            excluded = excluded_tier_tests(records, tiers, set())

            # Platform constraints are not tiers; a non-test file never counts.
            self.assertEqual(excluded, {"example/api": {
                "tags": ["integration", "stress"],
                "files": ["git_integration_test.go", "store_stress_test.go"],
                "constraints": {
                    "git_integration_test.go": "integration",
                    "store_stress_test.go": "stress && !race",
                },
            }})
            self.assertEqual(excluded_tier_tests(records, tiers, {"integration", "stress"}), {})

    def test_the_notice_names_the_targets_that_run_the_skipped_tests(self):
        notice = exclusion_notice("test:digest", {
            "example/api": {"tags": ["integration"], "files": ["a_integration_test.go", "b_integration_test.go"]},
        }, {"integration": ["test:full", "test:integration"]})
        self.assertIn("test:digest: 2 test files in 1 packages need build tags integration", notice)
        self.assertIn("test:full, test:integration run them", notice)

    def test_the_catalog_declares_the_integration_tier(self):
        tiers = tier_tags(planning.catalog())
        self.assertIn("test:integration", tiers["integration"])
        digest = next(stage for stage in planning.expand(["test:digest"]) if stage["kind"] == "go")
        self.assertNotIn("integration", flag_tags(digest["options"], digest["flags"]))

    def test_multi_tag_file_and_package_scope_require_matching_target(self):
        with tempfile.TemporaryDirectory() as root:
            name = self.write(root, "consumer_integration_linux_test.go",
                              "//go:build integration && linux && consumer_scanners")
            records = [{
                "ImportPath": "github.com/lycaon/lycaon/cmd/opengrep-artifact",
                "Dir": root,
                "IgnoredGoFiles": [name],
            }]
            catalog = planning.catalog()
            tiers = tier_tags(catalog)
            excluded = excluded_tier_tests(records, tiers, set())
            self.assertEqual(excluded["github.com/lycaon/lycaon/cmd/opengrep-artifact"]["tags"],
                             ["consumer_scanners", "integration"])
            notice = exclusion_notice("test:digest", excluded, tiers, catalog=catalog)
            self.assertIn("consumer_scanners", notice)
            self.assertIn("no target runs them", notice)
            self.assertNotIn("test:integration", notice)
            self.assertNotIn("test:full", notice)

        # Package-scoped target must not be named for a package it does not run.
        scoped = {
            "github.com/lycaon/lycaon/cmd/opengrep-artifact": {
                "tags": ["integration"],
                "files": ["cmd_integration_test.go"],
            }
        }
        notice = exclusion_notice("test:digest", scoped, tiers, catalog=catalog)
        self.assertIn("test:full", notice)
        self.assertNotIn("test:security", notice)
        self.assertNotIn("test:integration", notice)

    def test_two_packages_with_integration_and_stress_name_both_targets(self):
        with tempfile.TemporaryDirectory() as root1, tempfile.TemporaryDirectory() as root2:
            f1 = self.write(root1, "a_integration_test.go", "//go:build integration")
            f2 = self.write(root2, "b_stress_test.go", "//go:build stress")
            records = [
                {"ImportPath": "github.com/lycaon/lycaon/internal/foo", "Dir": root1, "IgnoredGoFiles": [f1]},
                {"ImportPath": "github.com/lycaon/lycaon/internal/git", "Dir": root2, "IgnoredGoFiles": [f2]},
            ]
            catalog = planning.catalog()
            tiers = tier_tags(catalog)
            excluded = excluded_tier_tests(records, tiers, set())
            notice = exclusion_notice("test:digest", excluded, tiers, catalog=catalog)
            self.assertIn("test:integration", notice)
            self.assertIn("test:stress", notice)
            self.assertNotIn("no target", notice)

    def test_one_package_with_integration_and_stress_files_names_both_targets(self):
        with tempfile.TemporaryDirectory() as root:
            f1 = self.write(root, "a_integration_test.go", "//go:build integration")
            f2 = self.write(root, "b_stress_test.go", "//go:build stress")
            records = [{
                "ImportPath": "github.com/lycaon/lycaon/internal/git",
                "Dir": root,
                "IgnoredGoFiles": [f1, f2],
            }]
            catalog = planning.catalog()
            tiers = tier_tags(catalog)
            excluded = excluded_tier_tests(records, tiers, set())
            notice = exclusion_notice("test:digest", excluded, tiers, catalog=catalog)
            self.assertIn("test:integration", notice)
            self.assertIn("test:stress", notice)
            self.assertNotIn("no target", notice)

    def test_or_build_constraint_accepts_either_target(self):
        with tempfile.TemporaryDirectory() as root:
            f1 = self.write(root, "dual_test.go", "//go:build integration || stress")
            records = [{
                "ImportPath": "github.com/lycaon/lycaon/internal/git",
                "Dir": root,
                "IgnoredGoFiles": [f1],
            }]
            catalog = planning.catalog()
            tiers = tier_tags(catalog)
            excluded = excluded_tier_tests(records, tiers, set())
            notice = exclusion_notice("test:digest", excluded, tiers, catalog=catalog)
            self.assertIn("test:integration", notice)
            self.assertIn("test:stress", notice)
            self.assertNotIn("no target", notice)
            self.assertEqual(excluded_tier_tests(records, tiers, {"integration"}), {})
            self.assertEqual(excluded_tier_tests(records, tiers, {"stress"}), {})

    def test_ordinary_integration_file_with_consumer_scanners_file_reports_each_group(self):
        with tempfile.TemporaryDirectory() as root1, tempfile.TemporaryDirectory() as root2:
            f1 = self.write(root1, "a_integration_test.go", "//go:build integration")
            f2 = self.write(root2, "consumer_integration_linux_test.go",
                            "//go:build integration && linux && consumer_scanners")
            records = [
                {"ImportPath": "github.com/lycaon/lycaon/internal/foo", "Dir": root1, "IgnoredGoFiles": [f1]},
                {"ImportPath": "github.com/lycaon/lycaon/cmd/opengrep-artifact", "Dir": root2, "IgnoredGoFiles": [f2]},
            ]
            catalog = planning.catalog()
            tiers = tier_tags(catalog)
            excluded = excluded_tier_tests(records, tiers, set())
            notice = exclusion_notice("test:digest", excluded, tiers, catalog=catalog)
            self.assertIn("test:integration", notice)
            self.assertIn("no target runs 1", notice)
            self.assertNotIn("no target runs them", notice)


if __name__ == "__main__":
    unittest.main()
