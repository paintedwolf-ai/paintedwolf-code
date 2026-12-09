"""The environment variables release builds and rehearsals pass to their children.

This module is the one definition of that environment. Nix evaluation and
builds (`nix.py`, `nix_runner.py`) and the desktop
upgrade rehearsal (`release_upgrade/host.py`) derive their child environment
from ``allowlisted``. A variable not named in ``ALLOWED`` is dropped, so a
credential reaches a build only if it is added here. Every name below says
why a build or a rehearsal child needs it; no credential belongs here.
``WITHHELD`` names the non-workflow variables the rehearsal's own modules read
that its children must never receive.
"""

from __future__ import annotations

import os
from typing import Mapping

ALLOWED = frozenset({
    # Process basics.
    "HOME", "LANG", "LC_ALL", "LC_CTYPE", "LOGNAME", "PATH", "SHELL", "TMPDIR", "USER",
    # Per-user configuration and caches: Git's global configuration (its safe.directory entries are what
    # Nix's libgit2 honours for a checkout another account owns) and the Nix fetcher and evaluation caches.
    "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
    # Nix client selection and certificate trust. Inline NIX_CONFIG is excluded: it can carry access tokens.
    "NIX_CONF_DIR", "NIX_PATH", "NIX_REMOTE", "NIX_SSL_CERT_FILE", "NIX_USER_CONF_FILES", "SSL_CERT_FILE",
    # Network egress on hosts that route through a proxy.
    "ALL_PROXY", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "all_proxy", "http_proxy", "https_proxy", "no_proxy",
    # macOS: the Xcode toolchain the workflows select for xcrun-dispatched tools, and the
    # CoreFoundation text encoding of the account that started the rehearsal.
    "DEVELOPER_DIR", "__CF_USER_TEXT_ENCODING",
})

WITHHELD = frozenset({
    # Hosted-runner facts and step files, read by the job's own process before it confines its environment.
    "GITHUB_ACTIONS", "GITHUB_OUTPUT", "GITHUB_STEP_SUMMARY", "RUNNER_ENVIRONMENT",
    # Release storage transport, endpoint and the S3 keys derived from the storage token; only publication reads them.
    "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "R2_S3_ENDPOINT", "RELEASE_R2_TRANSPORT",
    # The verification scheduler's progress file; the Nix runner writes it, Nix never reads it.
    "PW_TEST_STAGE_PROGRESS",
})


def allowlisted(source: Mapping[str, str] | None = None) -> dict[str, str]:
    """The allowlisted subset of ``source`` (the process environment by default)."""
    values = os.environ if source is None else source
    return {name: value for name, value in values.items() if name in ALLOWED}
