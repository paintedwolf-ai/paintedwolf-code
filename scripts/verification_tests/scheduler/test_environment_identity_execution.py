"""The declared environment must describe the checkout, not the call."""

import json
import shutil
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import verification_plan as planning


# Values a host stamps per invocation: a fresh address, a boot's capture paths,
# a session's own directory. Any of these inside the declared environment gives
# every request a different compatibility digest, which ends batch sharing
# without any visible failure.
PER_INVOCATION = {
    "PW_TEST_COMPLETION_FD": ("204", "211"),
    "HTTP_PROXY": ("http://127.0.0.1:51526", "http://127.0.0.1:51845"),
    "HTTPS_PROXY": ("http://127.0.0.1:51526", "http://127.0.0.1:51845"),
    "http_proxy": ("http://127.0.0.1:51526", "http://127.0.0.1:51845"),
    "https_proxy": ("http://127.0.0.1:51526", "http://127.0.0.1:51845"),
    "ALL_PROXY": ("socks5h://127.0.0.1:51527", "socks5h://127.0.0.1:51846"),
    "NO_PROXY": ("", ""),
    "GIT_SSH_COMMAND": ("ssh -o ProxyCommand=a", "ssh -o ProxyCommand=b"),
    "NODE_USE_ENV_PROXY": ("1", "1"),
    "LYCAON_DEBUG_SESSION_DIR": ("/c/debug/20260920T050553Z", "/c/debug/20260920T061201Z"),
    "LYCAON_LOG_FILE": ("/c/debug/a/sidecar.log", "/c/debug/b/sidecar.log"),
    "LYCAON_PROXY_TOKEN": ("6b2f…", "9d41…"),
    "LYCAON_SOCKS_PROXY": ("127.0.0.1:51527", "127.0.0.1:51846"),
    "LYCAON_API_TOKEN": ("token-a", "token-b"),
    "LYCAON_CONTROL_STDIN": ("1", "1"),
}

CHECKOUT_ENV = {
    "PATH": "/usr/bin:/bin",
    "HOME": "/Users/fixture",
    "GOFLAGS": "-mod=mod",
    "PW_TEST_WORKERS": "6",
}


class EnvironmentIdentityTests(unittest.TestCase):
    def test_two_invocations_of_one_checkout_share_a_digest(self):
        """Batch sharing keys on this environment."""
        first = dict(CHECKOUT_ENV)
        second = dict(CHECKOUT_ENV)
        for name, (a, b) in PER_INVOCATION.items():
            first[name] = a
            second[name] = b

        first_declared = planning.execution_environment(first)
        second_declared = planning.execution_environment(second)
        self.assertEqual(
            first_declared,
            second_declared,
            "the declared environment differs between two calls in one checkout; "
            "a per-invocation value reached it",
        )

    def test_private_scheduler_sources_participate_in_batch_source_identity(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            scripts = root / "scripts"
            scripts.mkdir()
            source = Path(planning.__file__).parent
            shutil.copytree(source / "verification_lifecycle", scripts / "verification_lifecycle",
                            ignore=shutil.ignore_patterns("__pycache__"))
            (scripts / "ci_policy").mkdir()
            for name in ("verification-plan.json", "verification_plan.py", "test-execution.py",
                         "ci_policy/resources.py", "ci_policy/resources.json"):
                shutil.copy2(source / name, scripts / name)
            with patch.object(planning, "CATALOG", scripts / "verification-plan.json"), \
                    patch.object(planning, "__file__", str(scripts / "verification_plan.py")):
                before = planning.compatibility(root, root / "task", CHECKOUT_ENV)
                for name in ("verification_lifecycle/custody.py", "verification_lifecycle/completion.py",
                             "verification_lifecycle/terminal.py", "ci_policy/resources.py"):
                    with self.subTest(owner=name):
                        owner = scripts / name
                        original = owner.read_text()
                        owner.write_text(original + "\n# changed exact owner source\n")
                        self.assertNotEqual(planning.compatibility(root, root / "task", CHECKOUT_ENV), before)
                        owner.write_text(original)
                        self.assertEqual(planning.compatibility(root, root / "task", CHECKOUT_ENV), before)
                policy_file = scripts / "ci_policy" / "resources.json"
                policy = json.loads(policy_file.read_text())
                policy["packages"]["example.com/m/fixture"] = {
                    "rss_mib": policy["default"]["rss_mib"],
                    "race_worker_cap": 3,
                }
                policy_file.write_text(json.dumps(policy))
                self.assertNotEqual(planning.compatibility(root, root / "task", CHECKOUT_ENV), before)

    def test_a_development_engine_reaches_the_run_and_separates_it(self):
        pinned = planning.execution_environment(CHECKOUT_ENV)
        override = {**CHECKOUT_ENV, "OPENGREP": "/engines/a/opengrep.bin", "OPENGREP_SHA256": "a" * 64}
        identities = [planning.compatibility(Path("/checkout"), Path("/checkout/task"), pinned)]
        for change in ({}, {"OPENGREP": "/engines/b/opengrep.bin"}, {"OPENGREP_SHA256": "b" * 64}):
            submitted = {**override, **change}
            declared = planning.execution_environment(submitted)
            self.assertEqual(declared, submitted)
            identities.append(planning.compatibility(Path("/checkout"), Path("/checkout/task"), declared))
        self.assertEqual(len(set(identities)), len(identities))

    def test_declared_environment_keeps_the_checkout_inputs(self):
        declared = planning.execution_environment(dict(CHECKOUT_ENV))
        for name in ("PATH", "HOME", "GOFLAGS"):
            self.assertIn(name, declared, f"{name} describes the checkout and must reach shared stages")

    def test_no_declared_name_or_prefix_admits_a_per_invocation_value(self):
        """A name list drifts; this asserts the rule instead."""
        declaration = planning.catalog()["environment"]
        admitted = [
            name
            for name in PER_INVOCATION
            if planning.declared_variable(name, declaration)
            and name not in planning.SCHEDULER_ENV
            and name not in planning.NETWORK_ENV
        ]
        self.assertEqual(
            admitted,
            [],
            "the catalog declares names or prefixes that admit per-invocation values",
        )

    def test_verification_declares_no_network_route(self):
        """Fixtures are repository-local; a live front door is not an input."""
        routed = planning.execution_environment(
            {**CHECKOUT_ENV, "HTTPS_PROXY": "http://127.0.0.1:9", "ALL_PROXY": "socks5h://127.0.0.1:10"}
        )
        self.assertNotIn("HTTPS_PROXY", routed)
        self.assertNotIn("ALL_PROXY", routed)


if __name__ == "__main__":
    unittest.main()
