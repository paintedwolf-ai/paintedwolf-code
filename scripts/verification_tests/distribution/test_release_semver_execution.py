"""Deterministic tests for linear SemVer parsing, comparisons, and platform projections."""

from __future__ import annotations

from collections.abc import Iterator
from contextlib import contextmanager
import unittest
from unittest import mock

from scripts import release_semver as semver


@contextmanager
def _record_visited_identifiers() -> Iterator[dict[str, list[str]]]:
    visited: dict[str, list[str]] = {"prerelease": [], "build": []}
    real_validate = semver._validate_identifier

    def _recording_validate(part: str, raw: str, *, reject_numeric_leading_zero: bool) -> None:
        role = "prerelease" if reject_numeric_leading_zero else "build"
        visited[role].append(part)
        real_validate(part, raw, reject_numeric_leading_zero=reject_numeric_leading_zero)

    with mock.patch.object(semver, "_validate_identifier", side_effect=_recording_validate):
        yield visited


class ReleaseSemVerTests(unittest.TestCase):
    def test_valid_versions_and_projections(self) -> None:
        stable = semver.parse("1.2.3")
        self.assertEqual(stable, semver.Version(1, 2, 3, None))
        self.assertEqual(stable.core, "1.2.3")
        self.assertEqual(stable.channel, "stable")
        self.assertEqual(semver.linux_package_version(stable), "1.2.3")
        self.assertEqual(semver.pacman_package_version(stable), "1.2.3")
        self.assertEqual(semver.windows_package_version(stable, 42), "1.2.42")

        preview = semver.parse("1.2.3-rc.1+build.001")
        self.assertEqual(preview, semver.Version(1, 2, 3, ("rc", "1")))
        self.assertEqual(preview.channel, "preview")
        self.assertEqual(semver.linux_package_version(preview), "1.2.3~rc.1")
        self.assertEqual(semver.pacman_package_version(preview), "1.2.3pre.rc.1")

        # Alphanumeric prerelease identifiers may start with 0; build metadata may contain '-'.
        self.assertEqual(semver.parse("0.0.0-01a.0-1.0"), semver.Version(0, 0, 0, ("01a", "0-1", "0")))
        self.assertEqual(semver.parse("1.2.3+build-1.002"), semver.Version(1, 2, 3, None))

    def test_comparison_precedence(self) -> None:
        ordered = [
            "1.0.0-alpha",
            "1.0.0-alpha.1",
            "1.0.0-alpha.beta",
            "1.0.0-beta",
            "1.0.0-beta.2",
            "1.0.0-beta.11",
            "1.0.0-rc.1",
            "1.0.0",
            "1.0.1",
            "1.1.0",
            "2.0.0",
        ]
        parsed = [semver.parse(item) for item in ordered]
        for index in range(len(parsed) - 1):
            self.assertEqual(semver.compare(parsed[index], parsed[index + 1]), -1)
            self.assertEqual(semver.compare(parsed[index + 1], parsed[index]), 1)
            self.assertEqual(semver.compare(parsed[index], parsed[index]), 0)
        self.assertEqual(semver.compare(semver.parse("1.0.0+a"), semver.parse("1.0.0+b")), 0)

    def test_rejects_malformed_and_non_ascii_versions(self) -> None:
        invalid = [
            "",
            "1.2",
            "1.2.3.4",
            "01.2.3",
            "1.02.3",
            "1.2.03",
            "1.2.3-",
            "1.2.3+",
            "1.2.3-01",
            "1.2.3-alpha.01",
            "1.2.3-a..b",
            "1.2.3-.a",
            "1.2.3-a.",
            "1.2.3+a..b",
            "1.2.3+.a",
            "1.2.3+a+b",
            "1.2.3-a!b",
            "1.2.3+a!b",
            "1.2.3\n",
            "1.2.\u0663",
            "1.2.3-\u0660",
            "1.2.3-α",
            "1.2.3+β",
        ]
        for candidate in invalid:
            with self.subTest(candidate=candidate):
                with self.assertRaises(ValueError):
                    semver.parse(candidate)

    def test_long_valid_and_malformed_versions_visit_identifiers_once(self) -> None:
        # Records single-pass identifier dispatch independently per role.
        prerelease_parts = [f"alpha{i}" for i in range(5000)]
        build_parts = [f"build{i:04d}" for i in range(5000)]
        long_valid = f"1.2.3-{'.'.join(prerelease_parts)}+{'.'.join(build_parts)}"

        with _record_visited_identifiers() as visited:
            parsed = semver.parse(long_valid)
        self.assertEqual(parsed.prerelease, tuple(prerelease_parts))
        self.assertEqual(visited["prerelease"], prerelease_parts)
        self.assertEqual(visited["build"], build_parts)

        malformed_cases = (
            ("prerelease", "-", ["a" * 50_000 + "!"]),
            ("prerelease", "-", [f"a{i}" for i in range(20_000)] + ["!"]),
            ("prerelease", "-", ["0a-" * 20_000 + "!"]),
            ("build", "+", [f"b{i}" for i in range(20_000)] + ["!"]),
        )
        for role, separator, parts in malformed_cases:
            malformed = f"1.2.3{separator}{'.'.join(parts)}"
            other_role = "build" if role == "prerelease" else "prerelease"
            with self.subTest(role=role, length=len(malformed)):
                with _record_visited_identifiers() as visited:
                    with self.assertRaises(ValueError):
                        semver.parse(malformed)
                self.assertEqual(visited[role], parts)
                self.assertEqual(visited[other_role], [])


if __name__ == "__main__":
    unittest.main()
