"""Protected-GUI AT-SPI latency driver for performance/workflow-and-bialy-latency (Decisions 080/081/083/095).

Measures real installed-product workflow turn latency (`session.prepare` and
`prompt.settle`) through ordinary AT-SPI controls (`ui_adapter.GuiToolTurn`)
against an ephemeral mock OpenAI-compatible `ProviderFixture` with ZERO
`api.token` usage (or `ToolTurn` when a standalone private API token is active).

Does NOT train or adopt Bialy; honestly reports `bialy_decision_latency` as
`unverified` in `sub_assertions`. A standalone private API turn does not show
installed GUI responsiveness, so it leaves `GUI-responsiveness` remaining (and overall
`status: "unverified"` unless a latency budget, witness, engine health, or
capture failure occurs, which fails closed with `status: "failed"` and retains
structured failure facts plus `app.streams()`).
"""
from __future__ import annotations

import math
from pathlib import Path
import statistics
import tempfile
import time

from .app import InstalledApp
from .desktop_ui import DesktopUI, interactive_window
from .provider import ProviderFixture
from .records import CaseFailed
from .security_boundary import successful_invocation
from .ui_adapter import GuiToolTurn
from .workflow import ToolTurn

WORKFLOW_LATENCY_SAMPLES = 3
# Wall-clock ceilings stay in force while the causes in OPEN_CAUSES have no analog (decision 271).
MAX_SESSION_PREPARE_MS = 30_000.0
MAX_PROMPT_SETTLE_MS = 60_000.0
# A one-tool turn costs one model request that emits the call and one that completes after its result.
MODEL_REQUESTS_PER_TURN = 2
# The first prompt of a session may add one tools-less utility request: its title.
UTILITY_REQUESTS_PER_TURN = 1
OPEN_CAUSES = {
    "session.prepare": ("redundant-provider-discovery", "polling-instead-of-events", "blocking-waits"),
    "prompt.settle": ("polling-instead-of-events", "transcript-renders-before-settle", "blocking-waits"),
}


TRANSCRIPT = "Conversation"
SETTLE_POLLS = 3
POLL_SECONDS = 0.25


def _transcript_identities(app) -> list[set] | None:
    """Accessible objects of the conversation log over settled polls; None when identity is unknown."""
    from .parallel.gui import AtspiSurface

    polls = []
    with DesktopUI(app) as ui:
        surface = AtspiSurface(ui)
        for index in range(SETTLE_POLLS):
            current = surface.identities(TRANSCRIPT, bool)
            if current is None:
                return None
            polls.append(current)
            if index < SETTLE_POLLS - 1:
                time.sleep(POLL_SECONDS)
    return polls if any(polls) else None


def _rerendered(polls: list[set]) -> int:
    """Objects a later poll no longer holds: a settled transcript only adds objects."""
    return sum(len(earlier - later) for index, earlier in enumerate(polls) for later in polls[index + 1:])


def _provider_work(provider, since: dict | None = None) -> dict:
    """Provider requests recorded so far, or since an earlier record of the same fixture."""
    since = since or {"model_requests": 0, "utility_requests": 0, "discovery_requests": 0,
                      "provider_errors": [], "refused_requests": []}
    rows = provider.observations[since["model_requests"] + since["utility_requests"]:]
    requests = [row for row in rows if not row.get("utility")]
    return {"model_requests": len(requests),
            "utility_requests": len(rows) - len(requests),
            "completed_requests": sum(1 for row in requests if row["completed"]),
            "discovery_requests": len(provider.discovery_observations) - since["discovery_requests"],
            "provider_errors": list(provider.errors[len(since["provider_errors"]):]),
            "refused_requests": list(provider.refusals[len(since["refused_requests"]):])}


def _distribution(values: list[float]) -> dict:
    if not values or any(not math.isfinite(v) or v < 0 for v in values):
        raise CaseFailed(f"workflow latency samples must be finite nonnegative numbers: {values!r}")
    ordered = sorted(values)
    return {
        "count": len(ordered),
        "min_ms": ordered[0],
        "median_ms": statistics.median(ordered),
        "max_ms": ordered[-1],
    }


def _open_turn(app: InstalledApp, provider: ProviderFixture, project: Path):
    """Select ToolTurn when a standalone private API token is active, else AT-SPI GuiToolTurn."""
    if app.observations.get("private_api_available") is True:
        return ToolTurn(app, provider, project), False
    return GuiToolTurn(app, provider, project), True


def _invocation_succeeded(results: list[dict], *, via_gui: bool) -> bool:
    if not via_gui:
        return successful_invocation(results)
    matches = [row for row in results if isinstance(row, dict) and row.get("tool") == "command"]
    if len(matches) != 1:
        return False
    row = matches[0]
    call_id = row.get("tool_call_id")
    return row.get("outcome") == "completed" and isinstance(call_id, str) and bool(call_id)


def workflow_samples_gui(binding: dict) -> tuple[dict, dict]:
    """Measure installed-product workflow turn latency via protected-GUI AT-SPI GuiToolTurn."""
    app = InstalledApp(binding)
    samples: dict[str, list[float]] = {"session.prepare": [], "prompt.settle": []}
    witnesses: list[dict] = []
    turn_work: list[dict] = []
    prepare_work: list[dict] = []
    transcript_objects: list[int | None] = []
    failures: list[dict] = []
    window: dict | None = None
    via_gui = True
    sub_assertions = {
        "protected_gui_workflow_turn_latency": "not_run",
        "bialy_decision_latency": "unverified: bialy-load-reference-and-turn-latency-not-wired",
    }

    with tempfile.TemporaryDirectory(prefix="pw-perf-workflow-gui-") as tmp:
        root_dir = Path(tmp)
        try:
            with app:
                window = interactive_window(app)
                initial_health = app.request("GET", "/health")
                if initial_health.get("status") != 200:
                    failures.append({
                        "reason": "installed-app-engine-unhealthy-before-turns",
                        "health_status": initial_health.get("status"),
                    })
                else:
                    for index in range(WORKFLOW_LATENCY_SAMPLES):
                        turn_project = root_dir / str(index)
                        turn_project.mkdir()
                        (turn_project / "fixture.txt").write_text(
                            "Installed performance fixture.\n", encoding="utf-8"
                        )
                        provider = ProviderFixture([
                            {
                                "name": "command",
                                "arguments": {"command": "printf installed-performance-fixture"},
                            }
                        ])
                        provider.answers_utility = True
                        with provider:
                            t_prepare = time.monotonic()
                            turn, via_gui = _open_turn(app, provider, turn_project)
                            with turn:
                                prepare_ms = (time.monotonic() - t_prepare) * 1000.0
                                samples["session.prepare"].append(prepare_ms)

                                prepared = _provider_work(provider)
                                prepare_work.append(prepared)
                                t_settle = time.monotonic()
                                turn.submit()
                                results = turn.wait(timeout=60.0)
                                settle_ms = (time.monotonic() - t_settle) * 1000.0
                                samples["prompt.settle"].append(settle_ms)

                                if not _invocation_succeeded(results, via_gui=via_gui):
                                    failures.append({
                                        "reason": "workflow-latency-fixture-command-failed",
                                        "sample_index": index,
                                        "results": results,
                                    })
                                    break
                                witnesses.append(dict(turn.observations))
                                if via_gui:
                                    polls = _transcript_identities(app)
                                    transcript_objects.append(None if polls is None else len(set().union(*polls)))
                                    if polls is not None and _rerendered(polls):
                                        failures.append({"analog": "prompt.settle.transcript-rerendered",
                                                         "sample_index": index, "dropped": _rerendered(polls)})
                            work = _provider_work(provider, since=prepared)
                            turn_work.append(work)
                            if (work["model_requests"] != MODEL_REQUESTS_PER_TURN or work["completed_requests"] != 1
                                    or work["utility_requests"] > UTILITY_REQUESTS_PER_TURN
                                    or work["provider_errors"]):
                                failures.append({"analog": "prompt.settle.redundant-model-requests",
                                                 "sample_index": index, **work})

                    if not failures:
                        post_health = app.request("GET", "/health")
                        if post_health.get("status") != 200:
                            failures.append({
                                "reason": "installed-app-engine-unhealthy-after-turns",
                                "health_status": post_health.get("status"),
                            })
        finally:
            app.stop()

    if not app.observations.get("capture_complete") or app.observations.get("output_limit"):
        failures.append({
            "reason": "performance-workflow-lost-bounded-process-capture",
            "capture_complete": app.observations.get("capture_complete"),
            "output_limit": app.observations.get("output_limit"),
        })

    measurements = {key: _distribution(vals) for key, vals in samples.items() if vals}
    if "session.prepare" in measurements and measurements["session.prepare"]["max_ms"] > MAX_SESSION_PREPARE_MS:
        failures.append({
            "metric": "session.prepare.max_ms",
            "measured_ms": measurements["session.prepare"]["max_ms"],
            "limit_ms": MAX_SESSION_PREPARE_MS,
        })
    if "prompt.settle" in measurements and measurements["prompt.settle"]["max_ms"] > MAX_PROMPT_SETTLE_MS:
        failures.append({
            "metric": "prompt.settle.max_ms",
            "measured_ms": measurements["prompt.settle"]["max_ms"],
            "limit_ms": MAX_PROMPT_SETTLE_MS,
        })

    sub_assertions["protected_gui_workflow_turn_latency"] = (
        "failed" if failures else "passed" if via_gui else "unverified: standalone-private-api-turns")
    observations = {
        "via": "protected_gui_atspi" if via_gui else "standalone_private_api",
        "via_gui": via_gui,
        "interactive_window": window,
        "workload": "deterministic-local-provider-command",
        "measurements_ms": measurements,
        "samples_ms": samples,
        "turn_work": turn_work,
        "prepare_work": prepare_work,
        "transcript_objects": transcript_objects,
        "open_causes": OPEN_CAUSES,
        "witnesses": witnesses,
        "failures": failures,
        "sub_assertions": sub_assertions,
        "app": app.observations,
        "remaining_requirements": [
            "Bialy-load-reference-and-turn-latency",
            "Bialy-quality-parity",
            "parallel-index-search-scan",
            *([] if via_gui else ["GUI-responsiveness"]),
        ],
    }
    return observations, app.streams()
