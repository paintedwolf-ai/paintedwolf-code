"""Unit and broken-app negative-control tests for performance/workflow-and-bialy-latency GUI driver."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

from linux_release.installed_cases import desktop_workflow_latency_gui as wlg, performance
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-amd64", "architecture": "amd64", "kind": "deb", "version": "1.1.0"},
}


class _FakeApp:
    def __init__(
        self,
        *,
        health_status: int = 200,
        post_health: int | None = None,
        capture_complete: bool = True,
        output_limit: bool = False,
    ):
        self._health = health_status
        self._post_health = health_status if post_health is None else post_health
        self._calls = 0
        self.observations = {"capture_complete": capture_complete, "output_limit": output_limit}
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        self._calls += 1
        return {"status": self._health if self._calls == 1 else self._post_health}

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeProvider:
    def __init__(self, *args, **kwargs):
        pass

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False


class _FakeTurn:
    def __init__(self, app, provider, project: Path, *, results=None, raise_on_enter=None):
        self._results = [{"status": "completed", "exit_code": 0}] if results is None else results
        self._raise_on_enter = raise_on_enter
        self.observations = {"via": "atspi_ui_adapter", "project": str(project)}

    def __enter__(self):
        if self._raise_on_enter is not None:
            raise self._raise_on_enter
        return self

    def __exit__(self, *args):
        return False

    def submit(self):
        return None

    def wait(self, timeout: float = 60.0):
        return list(self._results)


class WorkflowLatencyGuiTests(unittest.TestCase):
    def _run_samples(
        self,
        *,
        app: _FakeApp | None = None,
        results=None,
        step_sec: float = 0.05,
        raise_on_enter=None,
    ):
        app = app or _FakeApp()
        clock = {"t": 100.0}

        def mono():
            clock["t"] += step_sec
            return clock["t"]

        with (
            mock.patch.object(wlg, "InstalledApp", return_value=app),
            mock.patch.object(wlg, "ProviderFixture", _FakeProvider),
            mock.patch.object(
                wlg,
                "GuiToolTurn",
                side_effect=lambda a, p, d: _FakeTurn(a, p, d, results=results, raise_on_enter=raise_on_enter),
            ),
            mock.patch.object(wlg.time, "monotonic", side_effect=mono),
        ):
            return wlg.workflow_samples_gui(BINDING)

    def test_workflow_samples_gui_passes_sub_assertion_and_honestly_marks_bialy_unverified(self):
        obs, streams = self._run_samples(step_sec=0.05)
        self.assertEqual(obs["via"], "protected_gui_atspi")
        self.assertEqual(obs["failures"], [])
        self.assertEqual(obs["sub_assertions"]["protected_gui_workflow_turn_latency"], "passed")
        self.assertIn("unverified", obs["sub_assertions"]["bialy_decision_latency"])
        self.assertEqual(obs["measurements_ms"]["session.prepare"]["count"], wlg.WORKFLOW_LATENCY_SAMPLES)
        self.assertEqual(obs["measurements_ms"]["prompt.settle"]["count"], wlg.WORKFLOW_LATENCY_SAMPLES)
        self.assertEqual(streams, {"stdout": b"", "stderr": b""})

    def test_performance_execute_returns_unverified_when_clean_and_failed_when_budget_exceeded(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            # Clean measurement -> overall status 'unverified' (never fakes 'passed' while Bialy/macOS baseline unverified)
            clean_obs, clean_streams = self._run_samples(step_sec=0.05)
            with (
                mock.patch.object(performance.platform, "system", return_value="Linux"),
                mock.patch.object(performance.platform, "machine", return_value="x86_64"),
                mock.patch.object(performance, "workflow_samples_gui", return_value=(clean_obs, clean_streams)),
            ):
                res_clean = performance.execute(BINDING, "performance", "workflow-and-bialy-latency", root / "clean")
            self.assertEqual(res_clean["status"], "unverified")

            # Latency budget exceeded (step_sec=70s > 60s limit) -> failures non-empty -> status 'failed'
            slow_obs, slow_streams = self._run_samples(step_sec=70.0)
            self.assertEqual(slow_obs["sub_assertions"]["protected_gui_workflow_turn_latency"], "failed")
            self.assertTrue(len(slow_obs["failures"]) >= 1)
            with (
                mock.patch.object(performance.platform, "system", return_value="Linux"),
                mock.patch.object(performance.platform, "machine", return_value="x86_64"),
                mock.patch.object(performance, "workflow_samples_gui", return_value=(slow_obs, slow_streams)),
            ):
                res_slow = performance.execute(BINDING, "performance", "workflow-and-bialy-latency", root / "slow")
            self.assertEqual(res_slow["status"], "failed")

    def test_broken_app_negative_controls_raise_case_failed(self):
        # Missing/failed tool invocation witness -> CaseFailed
        with self.assertRaises(CaseFailed):
            self._run_samples(results=[])
        with self.assertRaises(CaseFailed):
            self._run_samples(results=[{"status": "failed", "exit_code": 1}])

        # Unhealthy engine before or after turns -> CaseFailed
        with self.assertRaises(CaseFailed):
            self._run_samples(app=_FakeApp(health_status=500))
        with self.assertRaises(CaseFailed):
            self._run_samples(app=_FakeApp(health_status=200, post_health=503))

        # Incomplete capture or output_limit -> CaseFailed
        with self.assertRaises(CaseFailed):
            self._run_samples(app=_FakeApp(capture_complete=False))
        with self.assertRaises(CaseFailed):
            self._run_samples(app=_FakeApp(output_limit=True))

        # Invalid negative latency distribution -> CaseFailed
        with self.assertRaises(CaseFailed):
            wlg._distribution([-1.0])

    def test_case_unavailable_propagates_without_corrupting_to_failed(self):
        with self.assertRaises(CaseUnavailable):
            self._run_samples(raise_on_enter=CaseUnavailable("installed-gui-composer-unavailable"))
