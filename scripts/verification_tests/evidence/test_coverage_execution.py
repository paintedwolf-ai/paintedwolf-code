"""Coverage reports reuse one test profile."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest

from coverage_policy import main, percentage

ROOT = Path(__file__).resolve().parents[3]


class CoverageExecutionTests(unittest.TestCase):
    def test_fractional_floors_do_not_truncate(self):
        self.assertEqual(main(["62.1", "62.9"]), 1)
        self.assertEqual(main(["62.9", "62.9"]), 0)
        self.assertEqual(main(["63.0", "62.9"]), 0)

    def test_invalid_percentage_is_rejected(self):
        for value in ("", "nan", "inf", "-1", "101", "Unknown"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                percentage(value)

    def test_aggregate_and_package_reports_share_one_test_run(self):
        with tempfile.TemporaryDirectory() as directory:
            fixture = Path(directory)
            # A toolchain root: test isolation selects the go under GOROOT.
            fake_go = fixture / "bin" / "go"
            fake_go.parent.mkdir()
            fake_go.write_text("""#!/usr/bin/env python3
import os
from pathlib import Path
import sys
root = Path(__file__).resolve().parents[1]
if sys.argv[1] == 'env':
    known = {'GOROOT': root, 'GOCACHE': root / 'go-cache', 'GOMODCACHE': root / 'go-mod', 'GOPATH': root / 'go-path'}
    print('\\n'.join(str(known[name]) for name in sys.argv[2:]))
elif sys.argv[1] == 'test':
    with Path(os.environ['COVERAGE_CALLS']).open('a') as calls:
        calls.write('test\\n')
    profile = next(arg.split('=', 1)[1] for arg in sys.argv if arg.startswith('-coverprofile='))
    Path(profile).write_text('mode: set\\ngithub.com/lycaon/lycaon/internal/fixture/a.go:1.1,2.1 10 1\\n')
    print('{"Package":"github.com/lycaon/lycaon/internal/fixture","Action":"pass"}')
elif sys.argv[1] == 'list':
    pass
elif sys.argv[1:3] == ['tool', 'cover']:
    print('total: (statements) 100.0%')
else:
    raise SystemExit('unexpected invocation: ' + repr(sys.argv))
""")
            fake_go.chmod(0o755)
            calls = fixture / "calls"
            env = {**os.environ, "PATH": str(fake_go.parent) + os.pathsep + os.environ["PATH"],
                   # The script takes real admission; an isolated queue keeps it off the shared one.
                   "PW_TEST_ARTIFACT_ROOT": str(fixture), "PW_TEST_EXECUTION_ROOT": str(fixture / "queue"),
                   "PW_TEST_WORKERS": "1",
                   "XDG_CACHE_HOME": str(fixture / "user-cache"),
                   "COVERAGE_CALLS": str(calls), "COVERAGE_MIN": "62",
                   "COVERAGE_PKG_MIN": "40", "COVERAGE_PKG_ENFORCE": "1"}
            result = subprocess.run(["bash", str(ROOT / "scripts/coverage-check.sh")],
                                    env=env, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(calls.read_text(), "test\n")
            self.assertIn("1 packages, none below 40%", result.stdout)
            self.assertIn("100.0%", result.stdout)

    def test_strict_coverprofile_reader_rejects_incomplete_rows_and_non_normalized_paths(self):
        from coverage_policy import profile_package_percentages, profile_total_percentage

        with tempfile.TemporaryDirectory() as directory:
            bad_cases = {
                "truncated_row": "mode: atomic\ngithub.com/lycaon/lycaon/internal/a/f.go:1.1,2.1 5\n",
                "dotdot_path": "mode: atomic\ngithub.com/lycaon/lycaon/internal/../a/f.go:1.1,2.1 5 1\n",
                "double_slash": "mode: atomic\ngithub.com/lycaon/lycaon/internal//a/f.go:1.1,2.1 5 1\n",
                "missing_mode": "github.com/lycaon/lycaon/internal/a/f.go:1.1,2.1 5 1\n",
            }
            for name, content in bad_cases.items():
                p = Path(directory) / f"{name}.out"
                p.write_text(content, encoding="utf-8")
                with self.subTest(case=name):
                    with self.assertRaises(ValueError):
                        profile_total_percentage(p)
                    with self.assertRaises(ValueError):
                        profile_package_percentages(p)
                    self.assertEqual(main(["profile-total", str(p)]), 2)
                    self.assertEqual(main(["profile-packages", str(p)]), 2)

            good = Path(directory) / "good.out"
            good.write_text(
                "mode: atomic\n"
                "github.com/lycaon/lycaon/internal/a/f.go:1.1,2.1 10 1\n"
                "github.com/lycaon/lycaon/internal/a/f.go:3.1,4.1 10 0\n",
                encoding="utf-8",
            )
            self.assertEqual(profile_total_percentage(good), "50.0")
            self.assertEqual(profile_package_percentages(good), [("github.com/lycaon/lycaon/internal/a", "50")])


if __name__ == "__main__":
    unittest.main()
