"""CF09 native Den coverage presentation fixtures, verifier, and dual-host runners.

Drives native Den's search stage, quick open (Crossbar), replace review, and
Files tree through warming, refreshing, failed, and incomplete coverage states
against the unmodified D1 `lycaon-dev` binary (D6, D14).
"""

from __future__ import annotations

from dataclasses import asdict, dataclass, field
import hashlib
import json
import os
from pathlib import Path
import stat
import subprocess
import time
from typing import Any

SURFACES: tuple[str, ...] = (
    "search_stage",
    "quick_open",
    "replace_review",
    "files_tree",
)

COVERAGE_STATES: tuple[str, ...] = (
    "warming",
    "refreshing",
    "failed",
    "incomplete",
)

NEEDLE_TOKEN = "CF09_COVERAGE_NEEDLE_20261127"

DECLARED_GAP_REASONS: frozenset[str] = frozenset(
    {
        "catalog_warming",
        "catalog_incomplete",
        "catalog_bounded",
        "catalog_failed",
        "catalog_refresh_failed",
        "catalog_refreshing",
        "executor_error",
        "index_warming",
        "files_skipped",
        "time_budget",
        "result_limit",
    }
)

EXPECTED_STATE_FACTS: dict[str, frozenset[str]] = {
    "warming": frozenset({"catalog_warming", "catalog_incomplete", "index_warming"}),
    "refreshing": frozenset({"catalog_refreshing"}),
    "failed": frozenset({"catalog_failed", "catalog_refresh_failed", "executor_error"}),
    "incomplete": frozenset(
        {
            "catalog_incomplete",
            "catalog_bounded",
            "limited_preview",
            "files_skipped",
            "time_budget",
            "result_limit",
        }
    ),
}

FILES_TREE_NOTICE_TESTIDS: frozenset[str] = frozenset(
    {
        "files-root-summary-coverage",
        "source-watch-notice",
        "files-tree-coverage-note",
        "review-inventory-status",
    }
)


@dataclass(frozen=True)
class FilesTreeNoticeClassification:
    """Typed classification of a rendered Files-tree / root-summary coverage notice."""

    visible: bool
    testid: str
    categories: tuple[str, ...]
    retry_offered: bool
    raw_text: str


def classify_files_tree_notice(
    notice_text: str,
    *,
    testid: str = "",
    retry_button_visible: bool = False,
) -> FilesTreeNoticeClassification:
    """Classify scoped Files-tree / root-summary notice text without false positives on plain results."""
    cleaned = " ".join(notice_text.split()).strip()
    low = cleaned.lower()
    if not cleaned:
        return FilesTreeNoticeClassification(
            visible=False,
            testid=testid,
            categories=(),
            retry_offered=False,
            raw_text="",
        )

    categories: list[str] = []
    if "could not be read" in low or "permission denied" in low or "index failed" in low:
        categories.append("catalog_failed")
    if "indexing budget" in low or "exceeded" in low or "bounded" in low:
        categories.append("catalog_bounded")
    if "still indexing" in low or "still being indexed" in low or "warming" in low or "indexing files" in low:
        categories.append("catalog_warming")
    if "refreshing" in low or "being updated" in low or "results refresh automatically" in low:
        categories.append("catalog_refreshing")
    if (
        "matches may be missing" in low
        or "incomplete" in low
        or "unavailable" in low
        or "still being indexed" in low
    ):
        categories.append("catalog_incomplete")

    retry_offered = retry_button_visible or ("retry file index" in low)
    # Require at least one recognized coverage-notice marker so plain result listings
    # or file counts in the pane can never pass as a coverage notice.
    visible = len(categories) > 0
    return FilesTreeNoticeClassification(
        visible=visible,
        testid=testid if visible else "",
        categories=tuple(sorted(set(categories))),
        retry_offered=retry_offered if visible else False,
        raw_text=cleaned,
    )


@dataclass(frozen=True)
class CoverageFixture:
    """Materialized synthetic project root for one CF09 coverage state."""

    state: str
    root_dir: Path
    needle_file: Path
    locked_dir: Path | None = None
    file_count: int = 0

    def project_metadata(self, response: dict[str, Any]) -> dict[str, str]:
        roots = response.get("roots") or []
        return {
            "id": str(response["id"]),
            "root_id": str(roots[0]["id"]) if roots else "",
            "name": f"CF09-{self.state}",
            "root_dir": str(self.root_dir),
        }

    def cleanup(self) -> None:
        """Restore permissions on locked directories before teardown."""
        if self.locked_dir is not None and self.locked_dir.exists():
            try:
                os.chmod(self.locked_dir, 0o755)
            except OSError:
                pass


def desktop_sidecar_environment(cfg_dir: Path, den_repo: Path, port: int, token: str) -> dict[str, str]:
    return {
        **os.environ,
        "LYCAON_CONFIG_DIR": str(cfg_dir),
        "LYCAON_CONFIG_ROOT": str(den_repo / "lycaon"),
        "LYCAON_ADDR": f"127.0.0.1:{port}",
        "LYCAON_API_TOKEN": token,
        "LYCAON_DEV": "1",
        "LYCAON_DEV_CORS": "1",
        "LYCAON_LLM_MOCK": "1",
        "NO_PROXY": "127.0.0.1,localhost",
    }


def prepare_desktop_run(
    config_path: Path, *, api_url: str, token: str, port: int, out_dir: Path,
    projects: dict[str, dict[str, str]], warming_roots: dict[str, str], slots: list[str] | None,
) -> dict[str, str]:
    """Write the shared desktop spec input and return its Playwright environment."""
    config = {
        "api_url": api_url, "token": token, "out_dir": str(out_dir), "needle": NEEDLE_TOKEN,
        "projects": projects, "warming_roots": warming_roots, "slots": slots or [],
    }
    config_path.write_text(json.dumps(config, indent=2), encoding="utf-8")
    return {
        "PLAYWRIGHT_E2E": "desktop",
        "PLAYWRIGHT_REUSE_SERVER": "1",
        "LYCAON_E2E_ADDR": f"127.0.0.1:{port}",
        "LYCAON_E2E_API_URL": api_url,
        "LYCAON_E2E_TOKEN": token,
        "LYCAON_E2E_BASE_URL": "http://127.0.0.1:1420",
        "CF09_RUN_CONFIG": str(config_path),
    }


def populate_large_tree(root: Path, file_count: int = 30000, *, include_needle: bool = True) -> int:
    """Create a multi-directory synthetic tree large enough for a real warming/refreshing window."""
    root.mkdir(parents=True, exist_ok=True)
    written = 0
    if include_needle:
        healthy = root / "healthy"
        healthy.mkdir(parents=True, exist_ok=True)
        (healthy / "target.txt").write_text(
            f"line1: {NEEDLE_TOKEN}\nline2: large_tree\n",
            encoding="utf-8",
        )
        written = 1

    per_dir = 50
    dirs = max(1, (file_count - written + per_dir - 1) // per_dir)
    payload = b"module file content for catalog indexing\n"
    for d in range(dirs):
        sub = root / f"pkg_{d // 25:02d}" / f"mod_{d:04d}"
        sub.mkdir(parents=True, exist_ok=True)
        for f in range(per_dir):
            if written >= file_count:
                break
            (sub / f"f_{f:02d}.txt").write_bytes(payload)
            written += 1
        if written >= file_count:
            break
    return written


def build_coverage_fixture(
    base_dir: Path,
    state: str,
    *,
    warming_file_count: int = 4000,
) -> CoverageFixture:
    """Materialize a real filesystem project root that induces `state` in D1 lycaon-dev."""
    if state not in COVERAGE_STATES:
        raise ValueError(f"unsupported CF09 coverage state: {state!r}")

    root = (base_dir / f"cf09_{state}").resolve()
    root.mkdir(parents=True, exist_ok=True)
    healthy = root / "healthy"
    healthy.mkdir(parents=True, exist_ok=True)
    needle_file = healthy / "target.txt"
    needle_file.write_text(
        f"line1: {NEEDLE_TOKEN}\nline2: fixture={state}\n",
        encoding="utf-8",
    )

    if state == "failed":
        locked = root / "locked_dir"
        locked.mkdir(parents=True, exist_ok=True)
        (locked / "hidden_secret.txt").write_text(
            f"unreadable: {NEEDLE_TOKEN}\n", encoding="utf-8"
        )
        os.chmod(locked, 0o000)
        return CoverageFixture(
            state=state,
            root_dir=root,
            needle_file=needle_file,
            locked_dir=locked,
            file_count=2,
        )

    if state == "incomplete":
        pw_dir = root / ".paintedwolf"
        pw_dir.mkdir(parents=True, exist_ok=True)
        (pw_dir / "source-scope.yaml").write_text(
            "version: 1\n"
            "budgets:\n"
            "  catalog:\n"
            "    directory_entries: 2\n"
            "    subtree_entries: 4\n"
            "    walk_entries: 6\n",
            encoding="utf-8",
        )
        wide = root / "wide_dir"
        wide.mkdir(parents=True, exist_ok=True)
        for i in range(10):
            (wide / f"item_{i:02d}.txt").write_text(
                f"wide {i} {NEEDLE_TOKEN}\n", encoding="utf-8"
            )
        return CoverageFixture(
            state=state,
            root_dir=root,
            needle_file=needle_file,
            file_count=11,
        )

    if state == "warming":
        # Keep the primary root small so the project workspace becomes 100% ready
        # immediately; fresh large roots are attached per-surface AFTER the UI is open.
        return CoverageFixture(
            state=state,
            root_dir=root,
            needle_file=needle_file,
            file_count=1,
        )

    # refreshing uses a settled large tree mutated across many subdirectories right
    # after each target UI surface is already open.
    written = populate_large_tree(root, file_count=warming_file_count, include_needle=False) + 1
    return CoverageFixture(
        state=state,
        root_dir=root,
        needle_file=needle_file,
        file_count=written,
    )


def mutate_for_refreshing(fixture: CoverageFixture, burst_count: int = 250) -> int:
    """Create a burst of new files in a settled tree to induce `catalog_refreshing`."""
    burst_dir = fixture.root_dir / "refresh_burst"
    burst_dir.mkdir(parents=True, exist_ok=True)
    for i in range(burst_count):
        (burst_dir / f"burst_{i:04d}.txt").write_text(
            f"burst {i} {NEEDLE_TOKEN}\n", encoding="utf-8"
        )
    return burst_count


def extract_declared_facts(
    api_response: dict[str, Any],
    *,
    root_id: str = "",
) -> tuple[str, ...]:
    """Extract typed coverage facts from a D1 search, source/search, replace, or index response.

    When `root_id` is provided and `coverage` contains per-root entries, only the
    matching root's coverage record is evaluated so another root's state cannot leak.
    """
    facts: set[str] = set()

    for issue in api_response.get("issues") or []:
        if isinstance(issue, dict):
            reason = str(issue.get("reason") or "")
            count = issue.get("count")
            if reason in DECLARED_GAP_REASONS and (count is None or int(count) > 0):
                facts.add(reason)

    state = str(api_response.get("state") or "")
    if state not in _API_STATE_TO_GAP:
        raise ValueError(f"undeclared API coverage state: {state!r}")
    mapped_gap = _API_STATE_TO_GAP[state]
    if mapped_gap is not None:
        facts.add(mapped_gap)

    if api_response.get("refreshing") is True:
        facts.add("catalog_refreshing")

    for root in api_response.get("coverage") or []:
        if not isinstance(root, dict):
            continue
        if root_id and str(root.get("root_id") or "") not in ("", root_id):
            continue
        r_state = str(root.get("state") or "")
        r_err = str(root.get("error") or "")
        if r_err or r_state == "failed":
            facts.add("catalog_refresh_failed" if r_state == "ready" else "executor_error")
        elif root.get("discovery_complete") is False:
            facts.add("catalog_incomplete" if r_state == "ready" else "catalog_warming")
        elif root.get("refreshing") is True:
            facts.add("catalog_refreshing")
        if int(root.get("bounded_directories") or 0) > 0:
            facts.add("catalog_bounded")
        if int(root.get("failed_directories") or 0) > 0:
            facts.add("catalog_failed")

    return tuple(sorted(facts))


_API_STATE_TO_GAP: dict[str, str | None] = {
    "": None,
    "ready": None,
    "ok": None,
    "complete": None,
    "completed": None,
    "warming": "catalog_warming",
    "preparing": "catalog_warming",
    "failed": "executor_error",
    "limited": "limited_preview",
}

DECLARED_TO_NOTICE_CATEGORIES: dict[str, frozenset[str]] = {
    "catalog_failed": frozenset({"catalog_failed"}),
    "catalog_refresh_failed": frozenset({"catalog_failed"}),
    "executor_error": frozenset({"catalog_failed"}),
    "catalog_bounded": frozenset({"catalog_bounded"}),
    "catalog_warming": frozenset({"catalog_warming"}),
    "index_warming": frozenset({"catalog_warming"}),
    "catalog_incomplete": frozenset({"catalog_incomplete", "catalog_warming", "catalog_bounded"}),
    "catalog_refreshing": frozenset({"catalog_refreshing"}),
}


@dataclass(frozen=True)
class PresentationObservation:
    """Typed observation of one native Den surface in one coverage state."""

    surface: str
    state: str
    platform: str  # "linux" | "macos"
    native_window: bool
    api_response: dict[str, Any]
    coverage_note_visible: bool
    coverage_note_testid: str = ""
    coverage_notice_categories: tuple[str, ...] = ()
    results_visible_count: int = 0
    empty_final_shown: bool = False
    apply_all_disabled: bool | None = None
    screenshot_path: str = ""
    notes: str = ""
    project_id: str = ""
    selected_root_id: str = ""
    query: str = ""
    scope: str = ""
    request_url: str = ""
    request_correlated: bool = True
    workspace_ready: bool = True


@dataclass(frozen=True)
class PresentationVerdict:
    """Verdict for one CF09 native Den surface × state slot."""

    surface: str
    state: str
    platform: str
    verdict: str  # "PASS" | "DEFECT" | "MISSING_OBSERVATION" | "BLOCKED"
    declared_facts: tuple[str, ...]
    violations: tuple[str, ...] = ()
    screenshot_path: str = ""
    project_id: str = ""
    scope: str = ""
    request_correlated: bool = True

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)


def verify_presentation_observation(obs: PresentationObservation) -> PresentationVerdict:
    """Verify CF09 acceptance rules against one typed native Den observation."""
    if obs.surface not in SURFACES:
        raise ValueError(f"unsupported surface: {obs.surface!r}")
    if obs.state not in COVERAGE_STATES:
        raise ValueError(f"unsupported state: {obs.state!r}")

    facts = extract_declared_facts(obs.api_response, root_id=obs.selected_root_id)
    violations: list[str] = []

    # Decision 037: separate fixture bring-up / missing observation from genuine presentation divergence.
    if not obs.workspace_ready or not obs.request_correlated:
        missing_reasons: list[str] = []
        if not obs.workspace_ready:
            missing_reasons.append("workspace_not_ready: opening overlay or loading gate still active")
        if not obs.request_correlated:
            missing_reasons.append("uncorrelated_request: frame not joined to Den's own scoped HTTP response")
        return PresentationVerdict(
            surface=obs.surface,
            state=obs.state,
            platform=obs.platform,
            verdict="MISSING_OBSERVATION",
            declared_facts=facts,
            violations=tuple(missing_reasons),
            screenshot_path=obs.screenshot_path,
            project_id=obs.project_id,
            scope=obs.scope,
            request_correlated=obs.request_correlated,
        )

    # Decision 042: require positive proof that the requested runtime state is
    # actually in effect in the captured Den API response before grading PASS.
    expected_for_state = EXPECTED_STATE_FACTS[obs.state]
    if not (set(facts) & expected_for_state):
        return PresentationVerdict(
            surface=obs.surface,
            state=obs.state,
            platform=obs.platform,
            verdict="UNVERIFIED",
            declared_facts=facts,
            violations=(
                f"requested_state_not_in_effect: state={obs.state} requires one of "
                f"{sorted(expected_for_state)}, got {list(facts)}",
            ),
            screenshot_path=obs.screenshot_path,
            project_id=obs.project_id,
            scope=obs.scope,
            request_correlated=obs.request_correlated,
        )

    # D14: A browser page never satisfies a native slot.
    if not obs.native_window:
        violations.append("not_native_window: D14 requires a real native Den desktop window")

    # Rule 2: An empty result is never shown as final while a root is warming or failed.
    warming_or_failed = (
        obs.state in ("warming", "failed")
        or bool(
            set(facts)
            & {
                "catalog_warming",
                "catalog_failed",
                "catalog_refresh_failed",
                "executor_error",
            }
        )
    )
    if warming_or_failed and obs.empty_final_shown:
        violations.append(
            f"false_final_empty: empty result shown as final while state={obs.state} facts={list(facts)}"
        )

    # Rule 1: Every declared coverage fact (including catalog_refreshing when it is
    # the active state) reaches the screen beside its results.
    if facts and not obs.coverage_note_visible:
        violations.append(
            f"missing_coverage_presentation: declared facts {list(facts)} did not reach the screen"
        )
    elif facts and (obs.surface == "files_tree" or obs.coverage_notice_categories):
        rendered_categories = set(obs.coverage_notice_categories)
        if not rendered_categories and obs.notes:
            rendered_categories = set(
                classify_files_tree_notice(
                    obs.notes,
                    testid=obs.coverage_note_testid,
                ).categories
            )
        unmatched = [
            f
            for f in facts
            if f in DECLARED_TO_NOTICE_CATEGORIES
            and not (rendered_categories & DECLARED_TO_NOTICE_CATEGORIES[f])
        ]
        if unmatched:
            violations.append(
                f"mismatched_coverage_presentation: declared facts {unmatched} "
                f"not matched by rendered notice categories {sorted(rendered_categories)}"
            )

    # Replace review contract (R01 / docs/search.md):
    if obs.surface == "replace_review":
        preview_state = str(obs.api_response.get("state") or "")
        if preview_state in ("limited", "preparing"):
            if obs.empty_final_shown:
                violations.append(
                    f"replace_false_final_empty: empty shown during preview state={preview_state}"
                )
            if obs.apply_all_disabled is not True:
                violations.append(
                    f"replace_apply_all_enabled: Apply all must be disabled in preview state={preview_state}"
                )

    verdict = "PASS" if not violations else "DEFECT"
    return PresentationVerdict(
        surface=obs.surface,
        state=obs.state,
        platform=obs.platform,
        verdict=verdict,
        declared_facts=facts,
        violations=tuple(violations),
        screenshot_path=obs.screenshot_path,
        project_id=obs.project_id,
        scope=obs.scope,
        request_correlated=obs.request_correlated,
    )


def native_slots(slots: list[str] | None) -> list[str]:
    expected = [f"{surface}:{state}" for surface in SURFACES for state in COVERAGE_STATES]
    if slots is None:
        return expected
    if not slots or len(set(slots)) != len(slots) or any(slot not in expected for slot in slots):
        raise ValueError("select each requested CF09 surface:state slot once")
    return slots


def native_presentation_passed(report_path: Path, slots: list[str]) -> bool:
    report = json.loads(report_path.read_text(encoding="utf-8"))
    platform = report.get("platform")
    verdicts = report["verdicts"]
    observed = {f"{item['surface']}:{item['state']}" for item in verdicts}
    return (bool(platform) and len(verdicts) == len(slots) and observed == set(slots)
            and all(item["verdict"] == "PASS" and item.get("platform") == platform for item in verdicts))


def write_presentation_evidence(
    out_dir: Path,
    *,
    platform: str,
    baseline_commit: str,
    binary_path: str,
    binary_sha256: str,
    verdicts: list[PresentationVerdict],
    extra_metadata: dict[str, Any] | None = None,
) -> Path:
    """Write retained CF09 presentation report and SHA-256 digest manifest."""
    out_dir.mkdir(parents=True, exist_ok=True)
    report = {
        "card": "CF09",
        "platform": platform,
        "baseline_commit": baseline_commit,
        "binary_path": binary_path,
        "binary_sha256": binary_sha256,
        "recorded_at_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "summary": {
            "total": len(verdicts),
            "passed": sum(1 for v in verdicts if v.verdict == "PASS"),
            "failed": sum(1 for v in verdicts if v.verdict == "DEFECT"),
            "unverified": sum(1 for v in verdicts if v.verdict == "UNVERIFIED"),
            "missing_observation": sum(1 for v in verdicts if v.verdict == "MISSING_OBSERVATION"),
            "blocked": sum(1 for v in verdicts if v.verdict == "BLOCKED"),
        },
        "verdicts": [v.to_dict() for v in verdicts],
        "metadata": extra_metadata or {},
    }
    report_path = out_dir / f"cf09_presentation_{platform}.json"
    report_path.write_text(
        json.dumps(report, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )

    digests: dict[str, str] = {}
    for path in sorted(out_dir.rglob("*")):
        if path.is_file() and path.name != "sha256_manifest.json":
            rel = path.relative_to(out_dir).as_posix()
            h = hashlib.sha256()
            with path.open("rb") as fh:
                for chunk in iter(lambda: fh.read(65536), b""):
                    h.update(chunk)
            digests[rel] = h.hexdigest()

    (out_dir / "sha256_manifest.json").write_text(
        json.dumps(digests, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    return report_path
