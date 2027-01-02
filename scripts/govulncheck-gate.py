#!/usr/bin/env python3
"""Run govulncheck on lycaon/ and fail on unallowlisted symbol-level findings."""
from __future__ import annotations

import os
import re
import subprocess
import sys
import threading
from pathlib import Path

from artifact_paths import bin_dir
from analysis_tools import ensure, toolchain
from verification_lifecycle.go_flags import cgo_analysis_environment

ROOT = Path(__file__).resolve().parent.parent
GO_DIR = ROOT / "lycaon"
BIN_DIR = bin_dir(ROOT)
GOVULNCHECK = BIN_DIR / "govulncheck"
ALLOWLIST = GO_DIR / "govulncheck-allowlist.yaml"
# The vendored database makes the verdict follow the source. Refresh the pin with
# ./task lint:vuln:vendor; upstream drift is caught by lint:vuln:fresh.
VULNDB = GO_DIR / "vulndb"
GOVULNCHECK_VERSION = "v1.10.0"
VULN_RE = re.compile(r"^Vulnerability #\d+: (GO-\d{4}-\d+)")
ALLOW_ID_RE = re.compile(r"^\s{2}(GO-\d{4}-\d+):")
REASON_RE = re.compile(r"^\s{4}reason:\s*(.+)")
GOOS_RE = re.compile(r"^\s{4}goos:\s*(\w+)\s*$")
# One whole-module analysis with tests outgrows a 16 GB hosted runner; each
# group still analyzes its packages' full dependency graph.
PACKAGE_GROUPS = 12
# A soft limit trades collector time for peak memory within a group.
MEMORY_LIMIT = "8GiB"


def load_allowlist() -> tuple[dict[str, str], dict[str, str]]:
    """Returns reasons by ID and, for entries reachable only on one OS, that GOOS."""
    if not ALLOWLIST.is_file():
        raise SystemExit(f"govulncheck gate: missing allowlist {ALLOWLIST}")

    allowed: dict[str, str] = {}
    goos: dict[str, str] = {}
    current_id: str | None = None
    reason_lines: list[str] = []

    def flush() -> None:
        nonlocal current_id, reason_lines
        if current_id is None:
            return
        reason = " ".join(part.strip() for part in reason_lines).strip()
        if not reason:
            raise SystemExit(
                f"govulncheck gate: allowlist entry {current_id} missing reason"
            )
        allowed[current_id] = reason
        current_id = None
        reason_lines = []

    for raw in ALLOWLIST.read_text(encoding="utf-8").splitlines():
        line = raw.rstrip()
        if line.strip().startswith("#") or not line.strip():
            continue
        id_match = ALLOW_ID_RE.match(line)
        if id_match:
            flush()
            current_id = id_match.group(1)
            continue
        if current_id is not None:
            reason_match = REASON_RE.match(line)
            goos_match = GOOS_RE.match(line)
            if goos_match:
                goos[current_id] = goos_match.group(1)
            elif reason_match:
                reason_lines.append(reason_match.group(1).strip())
            elif line.startswith("    reviewed:"):
                continue
            elif line.startswith("    "):
                reason_lines.append(line.strip())

    flush()
    return allowed, goos


def database_url() -> str:
    """LYCAON_VULNDB points the gate at upstream for the scheduled freshness run."""
    override = os.environ.get("LYCAON_VULNDB", "").strip()
    if override:
        return override
    if not (VULNDB / "index" / "modules.json").is_file():
        raise SystemExit(
            "govulncheck gate: no vendored database at "
            f"{VULNDB}; run ./task lint:vuln:vendor"
        )
    return VULNDB.as_uri()


def package_groups(env: dict[str, str]) -> list[list[str]]:
    packages = subprocess.run(
        ["go", "list", "./..."], cwd=GO_DIR, env=env, check=True, capture_output=True, text=True
    ).stdout.split()
    size = -(-len(packages) // PACKAGE_GROUPS)
    return [packages[start:start + size] for start in range(0, len(packages), size)]


def run_govulncheck(env: dict[str, str], packages: list[str]) -> subprocess.CompletedProcess[str]:
    # Stream as it is produced; a run killed by a deadline otherwise leaves an
    # empty log.
    process = subprocess.Popen(
        [str(GOVULNCHECK), "-db", database_url(), "-test", *packages],
        cwd=GO_DIR,
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        bufsize=1,
    )
    captured = {"stdout": [], "stderr": []}

    def pump(source, sink, target):
        for line in source:
            captured[target].append(line)
            sink.write(line)
            sink.flush()

    threads = [
        threading.Thread(target=pump, args=(process.stdout, sys.stdout, "stdout"), daemon=True),
        threading.Thread(target=pump, args=(process.stderr, sys.stderr, "stderr"), daemon=True),
    ]
    for thread in threads:
        thread.start()
    code = process.wait()
    for thread in threads:
        thread.join()
    return subprocess.CompletedProcess(
        process.args, code, "".join(captured["stdout"]), "".join(captured["stderr"])
    )


def parse_reported_ids(output: str) -> list[str]:
    ids: list[str] = []
    seen: set[str] = set()
    for line in output.splitlines():
        match = VULN_RE.match(line)
        if not match:
            continue
        vuln_id = match.group(1)
        if vuln_id not in seen:
            seen.add(vuln_id)
            ids.append(vuln_id)
    return ids


def main() -> int:
    compiler = toolchain(ROOT)
    ensure("govulncheck", ROOT, BIN_DIR, compiler)
    allowed, allowed_goos = load_allowlist()
    env = cgo_analysis_environment(os.environ, GO_DIR)
    env["GOTOOLCHAIN"] = compiler
    env.setdefault("GOMEMLIMIT", MEMORY_LIMIT)
    # The package loader probes language tags with GO111MODULE=off, which
    # disables toolchain switching through an older go executable on PATH.
    goroot = subprocess.check_output(["go", "env", "GOROOT"], cwd=GO_DIR, env=env, text=True).strip()
    env["PATH"] = os.pathsep.join([str(Path(goroot) / "bin"), *os.get_exec_path(env)])
    goos = subprocess.run(
        ["go", "env", "GOOS"], cwd=GO_DIR, env=env, check=True, capture_output=True, text=True
    ).stdout.strip()

    outputs: list[str] = []
    reported: list[str] = []
    seen_reported: set[str] = set()
    unparsed_groups: list[tuple[list[str], str]] = []
    for packages in package_groups(env):
        proc = run_govulncheck(env, packages)
        if proc.returncode not in (0, 3):
            return proc.returncode if proc.returncode is not None else 1
        outputs.append(proc.stdout)
        group_ids = parse_reported_ids(proc.stdout)
        if proc.returncode == 3 and not group_ids:
            unparsed_groups.append((packages, proc.stdout))
        for vid in group_ids:
            if vid not in seen_reported:
                seen_reported.add(vid)
                reported.append(vid)
    output = "".join(outputs)

    if unparsed_groups:
        print(
            "govulncheck gate: govulncheck exited 3 without any parseable vulnerability ID",
            file=sys.stderr,
        )
        for _, group_output in unparsed_groups:
            sys.stdout.write(group_output)
        return 1

    unallowlisted = [vid for vid in reported if vid not in allowed]
    stale = sorted(vid for vid in set(allowed) - set(reported) if allowed_goos.get(vid, goos) == goos)

    if unallowlisted:
        print("govulncheck: unallowlisted vulnerabilities affecting this module:", file=sys.stderr)
        for vid in unallowlisted:
            print(f"  - {vid}  https://pkg.go.dev/vuln/{vid}", file=sys.stderr)
        print(
            "Fix by upgrading dependencies or add a reviewed entry to "
            f"{ALLOWLIST.relative_to(ROOT)}.",
            file=sys.stderr,
        )
        sys.stdout.write(output)
        return 1

    if stale:
        print(
            "govulncheck gate: allowlist entries no longer reported (remove them): "
            + ", ".join(stale),
            file=sys.stderr,
        )
        return 1

    if reported:
        print(
            "govulncheck: clean ("
            + ", ".join(f"{vid} allowlisted" for vid in reported)
            + ")",
            file=sys.stderr,
        )
    else:
        print("govulncheck: no vulnerabilities affecting this module", file=sys.stderr)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
