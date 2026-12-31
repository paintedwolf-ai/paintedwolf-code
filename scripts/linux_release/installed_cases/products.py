"""Fixed installed product probes; neither observations nor arbitrary commands are cases."""
from __future__ import annotations

import json
from pathlib import Path
import re
import stat

from ..installed_evidence import GuestMarker
from ..support_matrix import support
from .process import run
from .records import retain
from ..campaign.runtime import PROCESS_STREAMS

GO_SCANNER_FIXTURES = Path(__file__).resolve().parents[3] / "lycaon/internal/scan/installed/fixtures.go"
_FIXTURE_ROW_RE = re.compile(
    r'^[ \t]*\{[ \t]*"([^"]+)"[ \t]*,[ \t]*"(?:\\.|[^"\\])*"[ \t]*,[ \t]*"([^"]*)"[ \t]*,[ \t]*(\d+)[ \t]*\}[ \t]*,[ \t]*$',
    re.MULTILINE,
)


def load_scanner_expected_findings(path: Path = GO_SCANNER_FIXTURES) -> dict[str, int]:
    """Derive expected finding counts directly from the Go installed-scanner fixture contract."""
    text = path.read_text(encoding="utf-8")
    block_match = re.search(r"var\s+fixtures\s*=\s*\[\]fixture\s*\{(.*?)\n\}", text, re.DOTALL)
    if not block_match:
        raise ValueError(f"missing fixtures table in {path}")
    body = block_match.group(1)
    row_lines = [line for line in body.splitlines() if line.lstrip().startswith("{")]
    parsed = _FIXTURE_ROW_RE.findall(body)
    if len(parsed) != len(row_lines):
        raise ValueError(f"failed to parse all fixture rows in {path}: parsed {len(parsed)} of {len(row_lines)}")
    expected: dict[str, int] = {}
    for filename, rule, _line in parsed:
        if filename in expected:
            raise ValueError(f"duplicate fixture entry {filename!r} in {path}")
        expected[filename] = 1 if rule else 0
    if not expected:
        raise ValueError(f"no fixture entries parsed from {path}")
    return expected


SCANNER_EXPECTED_FINDINGS = load_scanner_expected_findings()
SCANNER_FILES = set(SCANNER_EXPECTED_FINDINGS)
PROBES = {
    ("documents", "pinned-scanner-execution"): ("scan", "engines", "verify-installed"),
    ("documents", "helper-startup"): ("diagnostics", "document-core"),
}


def require_owned_guest(binding: dict, marker=Path("/etc/paintedwolf-qualification.json")) -> dict:
    import os
    declared = marker.lstat()
    if declared.st_uid != 0:
        raise ValueError("owned guest declaration is not administrator selected")
    physical = marker.resolve(strict=True)
    info = physical.stat()
    if (not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022
            or info.st_size > 4096 or os.getuid() == 0):
        raise ValueError("installed execution requires an owned disposable guest and nonroot test account")
    data = json.loads(physical.read_text())
    if (not isinstance(data, dict) or set(data) != GuestMarker.__required_keys__
            or type(data["format_version"]) is not int or data["format_version"] != 1
            or not isinstance(data["desktop"], str) or data["desktop"] not in {name.casefold() for name in support()["desktops"]}
            or not isinstance(data["package"], str) or not data["package"].strip()
            or data["package"] not in (binding["install_root"], binding["artifact"]["identity"].get("store_path"))):
        raise ValueError("owned guest marker differs from the selected installed package")
    return data


def scanner_report(raw: bytes, binding: dict) -> dict:
    report = json.loads(raw)
    root = str(Path(binding["install_root"]) / "engine-root")
    if (not isinstance(report, dict) or type(report.get("schema_version")) is not int
            or report["schema_version"] != 1 or report.get("status") != "passed" or report.get("code")
            or report.get("confined") is not True or report.get("goos") != "linux"
            or report.get("goarch") != binding["artifact"]["architecture"] or report.get("engine_root") != root):
        raise ValueError("installed scanner did not qualify the selected native confined runtime")
    binary = report.get("binary")
    image = binding["images"].get(binary)
    if image is None or (report.get("binary_sha256"), report.get("binary_bytes")) != (image["sha256"], image["bytes"]):
        raise ValueError("scanner report does not identify a final installed executable")
    cases = report.get("cases")
    if (not isinstance(cases, list) or len(cases) != len(SCANNER_FILES)
            or {case.get("file") for case in cases if isinstance(case, dict)} != SCANNER_FILES
            or any(not isinstance(case, dict) or case.get("passed") is not True
                   or type(case.get("findings")) is not int
                   or case["findings"] != SCANNER_EXPECTED_FINDINGS[case["file"]] for case in cases)):
        raise ValueError("installed scanner omitted or failed a required product fixture")
    return report


def execute(binding: dict, capability: str, case: str, evidence_root: Path) -> dict:
    key = (capability, case)
    if key not in PROBES:
        return {"id": case, "status": "unverified", "evidence": [], "reason": "native-case-driver-required"}
    require_owned_guest(binding)
    arguments = list(PROBES[key])
    if key == ("documents", "pinned-scanner-execution"):
        arguments += ["--root", str(Path(binding["install_root"]) / "engine-root")]
    result = run(binding, "pw", arguments)
    passed = result["exit_code"] == 0 and not result["timed_out"] and not result["output_limit"]
    validation = None
    if passed and key == ("documents", "pinned-scanner-execution"):
        try:
            scanner_report(result["stdout"], binding)
        except (ValueError, TypeError) as error:
            passed, validation = False, str(error)
    streams = {name: result.pop(name) for name in PROCESS_STREAMS}
    result["validation_error"] = validation
    return retain(binding, capability, case, evidence_root, "passed" if passed else "failed", result, streams)
