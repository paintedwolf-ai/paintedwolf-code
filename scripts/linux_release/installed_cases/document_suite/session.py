"""Run document families through isolated projects on the ordinary installed desktop."""
from __future__ import annotations

from functools import partial
from pathlib import Path
import tempfile

from ..app import InstalledApp
from ..ui_adapter import GuiToolTurn
from . import raster, recovery
from .turn import DocumentProvider


def qualify(binding, diagnostic, decode):
    profile = raster.language_profile(diagnostic)
    app = InstalledApp(binding)
    observations = {"language_profile": profile}
    families = [
        ("formats_and_recovery", 16, partial(recovery.verify, binding=binding)),
        ("raster_and_recovery", 24, partial(raster.verify, binding=binding, combined=profile, decode=decode)),
    ]
    try:
        with app:
            for family, expected, verify in families:
                group = {"cases": [], "passed": False}
                observations[family] = group
                initial = [{"name": "view_image", "arguments": {"path": "fixture.png"}}]
                with tempfile.TemporaryDirectory(prefix="pw-installed-documents-") as temporary:
                    with DocumentProvider.gui(initial, vision=True) as provider:
                        try:
                            with GuiToolTurn(app, provider, Path(temporary), vision=True) as turn:
                                group["session_id"] = turn.session_id
                                verify(turn, provider, cases=group["cases"])
                                group["health"] = app.request("GET", "/health")["status"]
                            group["passed"] = (len(group["cases"]) == expected and group["health"] == 200
                                               and all(row["passed"] for row in group["cases"]) and not provider.errors)
                        except (ValueError, OSError, TimeoutError, RuntimeError) as error:
                            group["error"] = str(error)
                        group["provider_errors"] = list(provider.errors)
    finally:
        app.stop()
    observations["application"] = app.observations
    observations["passed"] = (all(observations[name]["passed"] for name, _, _ in families)
                              and app.observations.get("capture_complete") is True and not app.observations.get("output_limit"))
    return observations, {"document-" + key: stream for key, stream in app.streams().items()}
