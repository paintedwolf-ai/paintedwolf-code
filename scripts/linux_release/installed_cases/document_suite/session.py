"""Run document families through isolated projects on the ordinary installed desktop."""
from __future__ import annotations

from contextlib import ExitStack
from functools import partial
from pathlib import Path
import tempfile

from ..app import InstalledApp
from ..ui_adapter import GuiToolTurn
from . import raster, recovery
from .turn import DocumentProvider


def qualify(binding, diagnostic, decode):
    app = InstalledApp(binding)
    observations = {}
    families = [
        ("formats_and_recovery", 16, partial(recovery.verify, binding=binding)),
        ("raster_and_recovery", 24, partial(raster.verify, binding=binding, decode=decode)),
    ]
    initial = [{"name": "view_image", "arguments": {"path": "fixture.png"}}]
    enrolled = False
    sessions = set()
    try:
        with app, DocumentProvider.gui(initial, vision=True) as provider, ExitStack() as stack:
            for family, expected, verify in families:
                group = {"cases": [], "passed": False}
                observations[family] = group
                arguments = {}
                if family == "raster_and_recovery":
                    try:
                        arguments["combined"] = raster.language_profile(diagnostic)
                    except ValueError as error:
                        group["error"] = str(error)
                        continue
                    observations["language_profile"] = arguments["combined"]
                # Provider selection is desktop-wide. Do it once, without
                # reopening Settings over the first family's long transcript.
                # Keep both owned projects alive until their GUI use ends.
                temporary = stack.enter_context(tempfile.TemporaryDirectory(prefix="pw-installed-documents-"))
                try:
                    candidate = GuiToolTurn(app, provider, Path(temporary).resolve(), vision=True)
                    if not enrolled:
                        turn = stack.enter_context(candidate)
                        enrolled = True
                    else:
                        turn = candidate.open_project()
                    if not turn.session_id or turn.session_id in sessions:
                        raise ValueError("document families require distinct installed sessions")
                    sessions.add(turn.session_id)
                    group["session_id"] = turn.session_id
                    verify(turn, provider, cases=group["cases"], **arguments)
                    group["health"] = app.request("GET", "/health")["status"]
                    group["passed"] = (len(group["cases"]) == expected and group["health"] == 200
                                       and all(row["passed"] for row in group["cases"]) and not provider.errors)
                except (ValueError, OSError, TimeoutError, RuntimeError) as error:
                    group["error"] = str(error)
                with provider.lock:
                    group["provider_errors"] = list(provider.errors)
                    # Preserve the per-family request bound and account for
                    # the previous family before starting a new project.
                    group["provider_requests"] = len(provider.observations)
                    provider.observations.clear()
    except (ValueError, OSError, TimeoutError, RuntimeError) as error:
        observations["error"] = str(error)
    finally:
        app.stop()
    observations["application"] = app.observations
    observations["passed"] = ("error" not in observations and all(observations.get(name, {}).get("passed") for name, _, _ in families)
                              and app.observations.get("capture_complete") is True and not app.observations.get("output_limit"))
    return observations, {"document-" + key: stream for key, stream in app.streams().items()}
