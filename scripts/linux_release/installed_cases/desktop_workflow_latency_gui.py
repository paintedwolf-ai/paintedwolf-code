"""Protected-GUI AT-SPI latency driver for performance/workflow-and-bialy-latency (Decisions 080/081/083/095).

Measures real installed-product workflow turn latency (`session.prepare` and
`prompt.settle`) through ordinary AT-SPI controls (`ui_adapter.GuiToolTurn`)
against an ephemeral mock OpenAI-compatible `ProviderFixture` with ZERO
`api.token` usage.

Does NOT train or adopt Bialy; honestly reports `bialy_decision_latency` and
`qualified_macos_reference` as `unverified` in `sub_assertions` (and overall
`status: "unverified"` unless a latency budget, witness, engine health, or
capture failure occurs, which fails closed with `status: "failed"`).
"""
from __future__ import annotations

import math
from pathlib import Path
import statistics
import tempfile
import time

from .app import InstalledApp
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable
from .ui_adapter import GuiToolTurn

WORKFLOW_LATENCY_SAMPLES = 3
MAX_SESSION_PREPARE_MS = 30_000.0
MAX_PROMPT_SETTLE_MS = 60_000.0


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


def _invocation_succeeded(results: list[dict]) -> bool:
    if not results:
        return False
    for row in results:
        if not isinstance(row, dict):
            continue
        status = str(row.get("status") or "").lower()
        if status in {"ok", "completed", "succeeded", "success"} or row.get("exit_code") == 0:
            return True
    return False


def workflow_samples_gui(binding: dict) -> tuple[dict, dict]:
    """Measure installed-product workflow turn latency via protected-GUI AT-SPI GuiToolTurn."""
    app = InstalledApp(binding)
    samples: dict[str, list[float]] = {"session.prepare": [], "prompt.settle": []}
    witnesses: list[dict] = []
    failures: list[dict] = []
    sub_assertions = {
        "protected_gui_workflow_turn_latency": "not_run",
        "bialy_decision_latency": "unverified: bialy-load-reference-and-turn-latency-not-wired",
        "qualified_macos_reference": "unverified: qualified-macos-reference-baseline-not-wired",
    }

    with tempfile.TemporaryDirectory(prefix="pw-perf-workflow-gui-") as tmp:
        root_dir = Path(tmp)
        try:
            with app:
                initial_health = app.request("GET", "/health")
                if initial_health.get("status") != 200:
                    raise CaseFailed(f"installed app engine /health returned {initial_health.get('status')}")

                for index in range(WORKFLOW_LATENCY_SAMPLES):
                    turn_project = root_dir / str(index)
                    turn_project.mkdir()
                    (turn_project / "fixture.txt").write_text("Installed performance fixture.\n", encoding="utf-8")
                    provider = ProviderFixture([
                        {"name": "command", "arguments": {"command": "printf installed-performance-fixture"}}
                    ])
                    with provider:
                        t_prepare = time.monotonic()
                        with GuiToolTurn(app, provider, turn_project) as turn:
                            prepare_ms = (time.monotonic() - t_prepare) * 1000.0
                            samples["session.prepare"].append(prepare_ms)

                            t_settle = time.monotonic()
                            turn.submit()
                            results = turn.wait(timeout=60.0)
                            settle_ms = (time.monotonic() - t_settle) * 1000.0
                            samples["prompt.settle"].append(settle_ms)

                            if not _invocation_succeeded(results):
                                sub_assertions["protected_gui_workflow_turn_latency"] = "failed"
                                raise CaseFailed(f"workflow latency fixture command did not succeed: {results!r}")
                            witnesses.append(dict(turn.observations))

                post_health = app.request("GET", "/health")
                if post_health.get("status") != 200:
                    raise CaseFailed(f"installed app engine unhealthy after workflow turns: {post_health.get('status')}")
        finally:
            app.stop()

    if not app.observations.get("capture_complete") or app.observations.get("output_limit"):
        raise CaseFailed("performance workflow lost its bounded process capture")

    measurements = {key: _distribution(vals) for key, vals in samples.items()}
    if measurements["session.prepare"]["max_ms"] > MAX_SESSION_PREPARE_MS:
        failures.append({
            "metric": "session.prepare.max_ms",
            "measured_ms": measurements["session.prepare"]["max_ms"],
            "limit_ms": MAX_SESSION_PREPARE_MS,
        })
    if measurements["prompt.settle"]["max_ms"] > MAX_PROMPT_SETTLE_MS:
        failures.append({
            "metric": "prompt.settle.max_ms",
            "measured_ms": measurements["prompt.settle"]["max_ms"],
            "limit_ms": MAX_PROMPT_SETTLE_MS,
        })

    sub_assertions["protected_gui_workflow_turn_latency"] = "failed" if failures else "passed"
    observations = {
        "via": "protected_gui_atspi",
        "workload": "deterministic-local-provider-command",
        "measurements_ms": measurements,
        "samples_ms": samples,
        "witnesses": witnesses,
        "failures": failures,
        "sub_assertions": sub_assertions,
        "remaining_requirements": [
            "Bialy-load-reference-and-turn-latency",
            "Bialy-quality-parity",
            "parallel-index-search-scan",
            "qualified-macos-reference",
        ],
    }
    return observations, app.streams()
