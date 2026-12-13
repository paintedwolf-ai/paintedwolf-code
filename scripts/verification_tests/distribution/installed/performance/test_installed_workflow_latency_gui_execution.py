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

GUI_RESULTS = [
    {"message_id": "msg-1", "tool_call_id": "call-1", "tool": "command", "outcome": "completed"}
]
API_RESULTS = [
    {
        "tool": "command",
        "tool_call_id": "call-1",
        "outcome": "completed",
        "invocation": {"tool": "command", "invoked": True, "status": "completed"},
    }
]


class _FakeApp:
    def __init__(
        self,
        *,
        private_api_available: bool = False,
        health_status: int = 200,
        post_health: int | None = None,
        capture_complete: bool = True,
        output_limit: bool = False,
    ):
        self._health = health_status
        self._post_health = health_status if post_health is None else post_health
        self._calls = 0
        self.observations = {
            "private_api_available": private_api_available,
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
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
        return {"app-stdout": b"perf-stdout", "app-stderr": b"perf-stderr"}


class _FakeProvider:
    # Model requests the next fixture records once the prompt is submitted: the call emission, then the
    # completion after its result. Requests and refusals while the session is prepared come first.
    requests = ({"completed": False}, {"completed": True})
    prepare_requests = ()
    prepare_errors = ()

    def __init__(self, *args, **kwargs):
        self.observations = [dict(row) for row in self.prepare_requests]
        self.discovery_observations = [{"path": "/v1/model/info"}]
        self.errors = list(self.prepare_errors)
        self.refusals = [None] * len(self.prepare_errors)

    def answer(self):
        self.observations.extend(dict(row) for row in self.requests)

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False


class _FakeTurn:
    def __init__(self, app, provider, project: Path, *, results=None, raise_on_enter=None):
        self._provider = provider
        self._results = list(GUI_RESULTS) if results is None else results
        self._raise_on_enter = raise_on_enter
        self.observations = {"via": "atspi_ui_adapter", "project": str(project)}

    def __enter__(self):
        if self._raise_on_enter is not None:
            raise self._raise_on_enter
        return self

    def __exit__(self, *args):
        return False

    def submit(self):
        self._provider.answer()

    def wait(self, timeout: float = 60.0):
        return list(self._results)


def engine_read(index: int, **extra) -> dict:
    """The engine snapshot at window edge index: before prepare, after prepare and after settle of each sample.
    Each session's prepare fetches its new provider's listing once."""
    sample, edge = divmod(index, 3)
    counters = {"runtime": {}, "model_discovery_fetches": {"fixture": sample + (1 if edge else 0)}}
    for family, names in extra.items():
        counters[family] = names
    return {"sequence": index, "goroutines": 9, "counters": counters, "gauges": {"declared_waits": {}}}


class WorkflowLatencyGuiTests(unittest.TestCase):
    # The conversation log's objects over settled polls: the reply may still be added.
    transcript = (("/m/1", "/m/2"), ("/m/1", "/m/2", "/m/3"), ("/m/1", "/m/2", "/m/3"))
    # The engine snapshot read at each window edge, by edge index.
    engine = staticmethod(engine_read)

    def _execute(
        self,
        root: Path,
        *,
        app: _FakeApp | None = None,
        results=None,
        step_sec: float = 0.05,
        raise_on_enter=None,
        window_unavailable: bool = False,
    ) -> tuple[dict, dict, _FakeApp]:
        app = app or _FakeApp()
        clock = {"t": 100.0}

        def mono():
            clock["t"] += step_sec
            return clock["t"]

        window_mock = (
            mock.patch.object(
                wlg,
                "interactive_window",
                side_effect=CaseUnavailable("desktop-window-unavailable"),
            )
            if window_unavailable
            else mock.patch.object(wlg, "interactive_window", return_value={"window": "den"})
        )

        edges = iter(range(1 << 10))

        with (
            mock.patch.object(wlg.work_snapshot, "enable_snapshot", return_value=None),
            mock.patch.object(wlg.work_snapshot, "disable_snapshot"),
            mock.patch.object(wlg.work_snapshot, "quiescent_read", side_effect=lambda: self.engine(next(edges))),
            mock.patch.object(performance.platform, "system", return_value="Linux"),
            mock.patch.object(performance.platform, "machine", return_value="x86_64"),
            mock.patch.object(wlg, "InstalledApp", return_value=app),
            mock.patch.object(wlg, "ProviderFixture", _FakeProvider),
            mock.patch.object(wlg, "_transcript_identities", side_effect=lambda _app: [set(p) for p in self.transcript]),
            window_mock,
            mock.patch.object(
                wlg,
                "GuiToolTurn",
                side_effect=lambda a, p, d: _FakeTurn(a, p, d, results=results, raise_on_enter=raise_on_enter),
            ),
            mock.patch.object(
                wlg,
                "ToolTurn",
                side_effect=lambda a, p, d: _FakeTurn(
                    a,
                    p,
                    d,
                    results=API_RESULTS if results is None else results,
                    raise_on_enter=raise_on_enter,
                ),
            ),
            mock.patch.object(wlg.time, "monotonic", side_effect=mono),
            mock.patch.object(performance, "parallel_samples_gui", side_effect=CaseUnavailable("not-under-test")),
        ):
            res = performance.execute(BINDING, "performance", "workflow-and-bialy-latency", root)
        doc = json.loads((root / "performance" / "workflow-and-bialy-latency" / "execution.json").read_text())
        return res, doc, app

    def test_workflow_samples_gui_passes_sub_assertion_and_honestly_marks_bialy_unverified(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            res, doc, app = self._execute(root / "gui", step_sec=0.05)
            self.assertEqual(res["status"], "unverified")
            self.assertTrue(app.stopped)
            obs = doc["observations"]
            self.assertEqual(obs["via"], "protected_gui_atspi")
            self.assertTrue(obs["via_gui"])
            self.assertEqual(obs["failures"], [])
            self.assertEqual(obs["sub_assertions"]["protected_gui_workflow_turn_latency"], "passed")
            self.assertIn("unverified", obs["sub_assertions"]["bialy_decision_latency"])
            self.assertNotIn("GUI-responsiveness", obs["remaining_requirements"])
            self.assertEqual(obs["measurements_ms"]["session.prepare"]["count"], wlg.WORKFLOW_LATENCY_SAMPLES)
            self.assertEqual(obs["measurements_ms"]["prompt.settle"]["count"], wlg.WORKFLOW_LATENCY_SAMPLES)
            self.assertEqual(obs["turn_work"], [{"model_requests": 2, "utility_requests": 0, "completed_requests": 1,
                                                 "discovery_requests": 0, "provider_errors": [], "refused_requests": []}] * 3)
            self.assertEqual(obs["prepare_work"], [{"model_requests": 0, "utility_requests": 0, "completed_requests": 0,
                                                    "discovery_requests": 1, "provider_errors": [], "refused_requests": []}] * 3)
            self.assertEqual([window["prepare"]["model_discovery_fetches"] for window in obs["engine_work"]],
                             [{"fixture": 1}] * 3)

            # Standalone private API fallback selects ToolTurn
            res_api, doc_api, _ = self._execute(
                root / "api", app=_FakeApp(private_api_available=True), step_sec=0.05
            )
            self.assertEqual(res_api["status"], "unverified")
            self.assertEqual(doc_api["observations"]["via"], "standalone_private_api")
            self.assertFalse(doc_api["observations"]["via_gui"])
            self.assertIn(
                "unverified", doc_api["observations"]["sub_assertions"]["protected_gui_workflow_turn_latency"]
            )
            self.assertIn("GUI-responsiveness", doc_api["observations"]["remaining_requirements"])

    def test_slow_turns_are_evidence_not_failures(self):
        with tempfile.TemporaryDirectory() as tmp:
            res, doc, _ = self._execute(Path(tmp), step_sec=70.0)
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(doc["observations"]["failures"], [])
        self.assertEqual(doc["observations"]["measurements_ms"]["prompt.settle"]["max_ms"], 70_000.0)

    def test_each_window_is_judged_on_counted_engine_work(self):
        def polled_settle(index):
            return engine_read(index, poll_iterations={"prompt_run.bgprocess.Terminal.ReadPTY": (index + 1) // 3})

        def undeclared_prepare_wait(index):
            return engine_read(index, blocking_waits={"createSession.discovery_fetch": (index + 2) // 3})

        def second_fetch(index):
            read = engine_read(index)
            read["counters"]["model_discovery_fetches"]["fixture"] += 1 if index >= 1 else 0
            return read

        cases = {
            "prompt.settle.polls": polled_settle,
            "session.prepare.blocking-waits": undeclared_prepare_wait,
            "session.prepare.redundant-discovery": second_fetch,
        }
        for analog, engine in cases.items():
            with self.subTest(analog=analog), tempfile.TemporaryDirectory() as tmp, \
                    mock.patch.object(self, "engine", engine):
                res, doc, _ = self._execute(Path(tmp), step_sec=0.05)
                self.assertEqual(res["status"], "failed")
                self.assertIn(analog, [failure["analog"] for failure in doc["observations"]["failures"]])

    def test_declared_waits_must_not_grow_from_turn_to_turn(self):
        def growing(index):
            read = engine_read(index, api_requests={"search": index}, blocking_waits={"search.watcher_settle": index * index})
            read["gauges"]["declared_waits"] = {"search.watcher_settle": 1 << 10}
            return read

        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(self, "engine", growing):
            res, doc, _ = self._execute(Path(tmp), step_sec=0.05)
        self.assertEqual(res["status"], "failed")
        self.assertEqual({f["analog"] for f in doc["observations"]["failures"]},
                         {"session.prepare.declared-waits-grew", "prompt.settle.declared-waits-grew"})

    def test_unread_engine_counts_leave_the_case_unverified(self):
        def unread(index):
            return {**engine_read(index), "gauges": {}}

        def missing(index):
            raise CaseUnavailable("installed engine does not keep its work snapshot")

        for engine, reason in ((unread, "blocking-waits-and-polls"), (missing, "engine-work-snapshot")):
            with self.subTest(reason=reason), tempfile.TemporaryDirectory() as tmp, \
                    mock.patch.object(self, "engine", engine):
                res, doc, _ = self._execute(Path(tmp), step_sec=0.05)
                self.assertEqual(res["status"], "unverified")
                self.assertEqual(doc["observations"]["failures"], [])
                self.assertIn(f"workflow-analogs-unread:{reason}", doc["observations"]["remaining_requirements"])

    def test_a_repeated_model_request_fails_the_turn(self):
        with tempfile.TemporaryDirectory() as tmp, \
                mock.patch.object(_FakeProvider, "requests", ({"completed": False},) * 2 + ({"completed": True},)):
            res, doc, _ = self._execute(Path(tmp), step_sec=0.05)
        self.assertEqual(res["status"], "failed")
        self.assertEqual(doc["observations"]["failures"][0], {
            "analog": "prompt.settle.redundant-model-requests", "sample_index": 0, "model_requests": 3,
            "utility_requests": 0, "completed_requests": 1, "discovery_requests": 0, "provider_errors": [], "refused_requests": []})

    def test_a_session_title_request_is_counted_apart_and_bounded(self):
        title = {"completed": False, "utility": True}
        with tempfile.TemporaryDirectory() as tmp, \
                mock.patch.object(_FakeProvider, "requests", (title, *_FakeProvider.requests)):
            res, doc, _ = self._execute(Path(tmp) / "one", step_sec=0.05)
            self.assertEqual(doc["observations"]["failures"], [])
            self.assertEqual(doc["observations"]["turn_work"][0]["utility_requests"], 1)
            self.assertEqual(doc["observations"]["turn_work"][0]["model_requests"], 2)
        with tempfile.TemporaryDirectory() as tmp, \
                mock.patch.object(_FakeProvider, "requests", (title, title, *_FakeProvider.requests)):
            res, doc, _ = self._execute(Path(tmp), step_sec=0.05)
        self.assertEqual(res["status"], "failed")
        self.assertEqual(doc["observations"]["failures"][0]["utility_requests"], 2)

    def test_a_transcript_object_replaced_after_settle_fails_the_turn(self):
        with tempfile.TemporaryDirectory() as tmp:
            res, doc, _ = self._execute(Path(tmp) / "kept", step_sec=0.05)
            self.assertEqual(doc["observations"]["failures"], [])
            self.assertEqual(doc["observations"]["transcript_objects"], [3, 3, 3])
            with mock.patch.object(self, "transcript", (("/m/1", "/m/2"), ("/m/1", "/m/9"), ("/m/1", "/m/9"))):
                res, doc, _ = self._execute(Path(tmp) / "remounted", step_sec=0.05)
        self.assertEqual(res["status"], "failed")
        self.assertEqual(doc["observations"]["failures"][0],
                         {"analog": "prompt.settle.transcript-rerendered", "sample_index": 0, "dropped": 2})

    def test_requests_while_the_session_is_prepared_are_recorded_apart_from_the_turn(self):
        with tempfile.TemporaryDirectory() as tmp, \
                mock.patch.object(_FakeProvider, "prepare_requests", ({"completed": False},)), \
                mock.patch.object(_FakeProvider, "prepare_errors", ("ValueError",)):
            res, doc, _ = self._execute(Path(tmp), step_sec=0.05)
        self.assertEqual(res["status"], "unverified")
        obs = doc["observations"]
        self.assertEqual(obs["failures"], [])
        self.assertEqual(obs["prepare_work"][0], {"model_requests": 1, "utility_requests": 0, "completed_requests": 0,
                                                  "discovery_requests": 1, "provider_errors": ["ValueError"],
                                                  "refused_requests": [None]})
        self.assertEqual(obs["turn_work"][0]["model_requests"], 2)

    def test_a_refused_request_during_the_turn_fails_it(self):
        def refuse(provider):
            provider.observations.extend(dict(row) for row in provider.requests)
            provider.errors.append("ValueError")
            provider.refusals.append({"model_matches": True, "stream": True, "roles": ["system", "user"], "tools": []})

        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(_FakeProvider, "answer", refuse):
            res, doc, _ = self._execute(Path(tmp), step_sec=0.05)
        self.assertEqual(res["status"], "failed")
        self.assertEqual(doc["observations"]["failures"][0]["provider_errors"], ["ValueError"])
        self.assertEqual(doc["observations"]["failures"][0]["refused_requests"][0]["tools"], [])

    def test_broken_app_negative_controls_fail_closed_through_performance_execute_with_streams(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cases = [
                ("empty_results", {"results": []}),
                ("legacy_schema_without_outcome", {"results": [{"status": "completed", "exit_code": 0}]}),
                ("tool_error_outcome", {"results": [{"tool": "command", "tool_call_id": "c1", "outcome": "error"}]}),
                ("unhealthy_before", {"app": _FakeApp(health_status=500)}),
                ("unhealthy_after", {"app": _FakeApp(health_status=200, post_health=503)}),
                ("incomplete_capture", {"app": _FakeApp(capture_complete=False)}),
                ("output_limit", {"app": _FakeApp(output_limit=True)}),
            ]
            for name, kwargs in cases:
                with self.subTest(case=name):
                    case_root = root / name
                    res, doc, app = self._execute(case_root, **kwargs)
                    self.assertEqual(res["status"], "failed")
                    self.assertTrue(app.stopped)
                    obs = doc["observations"]
                    self.assertTrue(len(obs["failures"]) >= 1)
                    self.assertEqual(obs["sub_assertions"]["protected_gui_workflow_turn_latency"], "failed")
                    # Verify app streams were retained on failure
                    evidence_dir = case_root / "performance" / "workflow-and-bialy-latency"
                    self.assertEqual((evidence_dir / "app-stdout.bin").read_bytes(), b"perf-stdout")
                    self.assertEqual((evidence_dir / "app-stderr.bin").read_bytes(), b"perf-stderr")

            # Invalid negative latency distribution raises CaseFailed
            with self.assertRaises(CaseFailed):
                wlg._distribution([-1.0])

    def test_case_unavailable_propagates_without_corrupting_to_failed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with self.assertRaises(CaseUnavailable):
                self._execute(root / "no-window", window_unavailable=True)
            with self.assertRaises(CaseUnavailable):
                self._execute(
                    root / "no-composer",
                    raise_on_enter=CaseUnavailable("installed-gui-composer-unavailable"),
                )
