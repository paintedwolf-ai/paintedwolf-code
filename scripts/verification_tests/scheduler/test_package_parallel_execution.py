"""Check the two Go concurrency bounds at each package launch."""

import unittest

from verification_lifecycle.go_flags import go_flags
from verification_lifecycle.package_workers import allocate, binary_limits, package_workers
from verification_plan import catalog, expand
from verification_resources import bounded_environment, go_stage_environment


class PackageParallelTests(unittest.TestCase):
    def test_each_declared_go_stage_fits_every_mix_of_running_binaries(self):
        for name in catalog()["go"]:
            stage, = expand([name])
            flags = [*stage["options"], *stage["flags"]]
            race = go_flags({}, flags).race
            explicit = [flag.replace("-parallel=", "-test.parallel=") for flag in flags
                        if flag.startswith("-parallel=")]
            for grant in range(1, 49):
                for count in {1, 2, 3, max(1, grant - 1), grant, grant + 1}:
                    packages = [f"fixture/p{i}" for i in range(count)]
                    history = {p: 1000 if i == 0 else 1 for i, p in enumerate(packages)}
                    env = allocate({}, grant, packages, history, race, flags)
                    env = bounded_environment(go_stage_environment(env, grant, packages, race), grant)
                    widths = []
                    for package in packages:
                        width, arguments = binary_limits(env, package, explicit)
                        self.assertEqual(arguments, [f"-test.parallel={width}"])
                        self.assertGreater(width, 0)
                        for flag in explicit:
                            self.assertLessEqual(width, int(flag.split("=")[1]))
                        widths.append(width)
                    slots = int(env["GO_TEST_P"])
                    # Any subset of the binaries can run while the other slots compile.
                    bounds = sorted([*widths, *([int(env["GOMAXPROCS"])] * slots)], reverse=True)
                    self.assertLessEqual(sum(bounds[:slots]), grant, (name, grant, count))

    def test_rounding_leaves_the_longer_package_a_worker_even_with_a_small_skew(self):
        self.assertEqual(package_workers(5, ["a", "b"], {"a": 5, "b": 6}), (2, 2, {"b": 3}))
        self.assertEqual(package_workers(5, ["a", "b"], {"a": 5, "b": 5}), (2, 2, {}))

    def test_lower_limits_apply_to_the_binary_without_changing_selection(self):
        selector = "-test.run=^-test.parallel=3$"
        for cap, flags, expected in ((4, [], 3), (1, [], 1), (4, ["-test.parallel=2"], 2),
                                     (4, ["-test.parallel=1", "-test.parallel=4"], 1)):
            env = {"GOMAXPROCS": "3", "GO_TEST_PARALLEL": str(cap)}
            workers, arguments = binary_limits(env, "p", [selector, *flags])
            self.assertEqual((workers, arguments), (expected, [f"-test.parallel={expected}", selector]))
        with self.assertRaises(ValueError):
            binary_limits(env, "p", ["-test.parallel=0"])
