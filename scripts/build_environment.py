"""The environment variables release builds and rehearsals pass to their children.

This module is the one definition of that environment. Nix evaluation and
builds (`linux_release/nix.py`, `linux_release/nix_runner.py`) and the desktop
upgrade rehearsal (`release_upgrade/host.py`) derive their child environment
from ``allowlisted``. A variable not named in ``ALLOWED`` is dropped, so a
credential reaches a build only if it is added here.
"""

from __future__ import annotations

import os
from typing import Mapping

ALLOWED = frozenset({
    # Process basics.
    "HOME", "LANG", "LC_ALL", "LC_CTYPE", "LOGNAME", "PATH", "SHELL", "TMPDIR", "USER",
    # Per-user configuration and caches, including the Nix fetcher and evaluation caches.
    "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
    # Nix client selection and certificate trust. Inline NIX_CONFIG is excluded: it can carry access tokens.
    "NIX_CONF_DIR", "NIX_PATH", "NIX_REMOTE", "NIX_SSL_CERT_FILE", "NIX_USER_CONF_FILES", "SSL_CERT_FILE",
    # Network egress on hosts that route through a proxy.
    "ALL_PROXY", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "all_proxy", "http_proxy", "https_proxy", "no_proxy",
})


def allowlisted(source: Mapping[str, str] | None = None) -> dict[str, str]:
    """The allowlisted subset of ``source`` (the process environment by default)."""
    values = os.environ if source is None else source
    return {name: value for name, value in values.items() if name in ALLOWED}
