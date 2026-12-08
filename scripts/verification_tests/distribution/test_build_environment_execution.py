"""Release builds and the desktop rehearsal pass only the allowlisted environment to their children."""
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from linux_release.build_environment import ALLOWED, allowlisted
import release_upgrade.host as host
from verification_tests.ci.workflows import credential_variables


class BuildEnvironmentTests(unittest.TestCase):
    def test_no_credential_a_workflow_provides_is_allowlisted(self):
        for name in sorted(credential_variables()):
            with self.subTest(name=name):
                self.assertNotIn(name, ALLOWED)

    def test_a_variable_passes_exactly_when_it_is_allowlisted(self):
        source = {name: "allowed" for name in ALLOWED} | {name: "credential" for name in credential_variables()}
        result = allowlisted(source)
        for name in sorted(source):
            with self.subTest(name=name):
                self.assertEqual(name in result, name in ALLOWED)
                if name in result:
                    self.assertEqual(result[name], source[name])

    def test_an_admitted_rehearsal_host_keeps_only_allowlisted_variables(self):
        with tempfile.TemporaryDirectory() as home:
            runner = {"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted",
                      "HOME": home, "PATH": os.environ["PATH"]}
            provided = {**runner, **{name: "credential" for name in credential_variables()}}
            with patch.object(host.platform, "system", return_value="Darwin"), \
                    patch.object(host.platform, "machine", return_value="arm64"), \
                    patch("pwd.getpwuid", return_value=SimpleNamespace(pw_dir=home)), \
                    patch.dict(host.os.environ, provided, clear=True):
                self.assertEqual(host.require_disposable_host(), Path(home).resolve() / ".config/paintedwolf")
                self.assertEqual(dict(host.os.environ), allowlisted(provided))


if __name__ == "__main__":
    unittest.main()
