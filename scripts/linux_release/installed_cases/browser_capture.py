"""Browser capture and download driver (fail-closed until installed-app download path is wired)."""
from __future__ import annotations

from .records import CaseUnavailable


def capture_and_download(binding: dict) -> tuple[str, dict, dict]:
    """Fail closed until the installed app drives browser capture and download end-to-end.

    Per Coordinator Decision 080, invoking chrome-headless-shell (browser-observer)
    directly as a proxy does not prove the installed app's own browser capture
    and download workflow.
    """
    raise CaseUnavailable('installed-app-browser-capture-and-download-interaction-required')
