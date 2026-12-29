"""In-process Go harness scaffolding (D7 & Decision 010 para 11).

Enforces:
- Explicit verified D1 `--product-root` (never defaults to the D2 harness checkout)
- Exact D1 commit (`3bb1464d22dd0a38a149d37610810e7a0324e8cf`) and tree
  (`a05c37487b1254b32be0640bcf47c0d52172f088`) verification
- Validated test-only overlay files staged in a dedicated verification worktree
- Managed Go test admission and retention of the captured source receipt
"""
from __future__ import annotations

from dataclasses import dataclass, field
import fcntl
import hashlib
import json
import pathlib
import re
import subprocess
import sys
from typing import Any, Mapping, Sequence


_SCRIPTS = str(pathlib.Path(__file__).resolve().parents[2])
if _SCRIPTS not in sys.path:
    sys.path.insert(0, _SCRIPTS)
from verification_results import GO_EXECUTED_ACTIONS


D1_EXPECTED_COMMIT: str = "3bb1464d22dd0a38a149d37610810e7a0324e8cf"
D1_EXPECTED_TREE: str = "a05c37487b1254b32be0640bcf47c0d52172f088"
HARNESS_ROOT: pathlib.Path = pathlib.Path(__file__).resolve().parents[3]

DEFAULT_INPROCESS_PACKAGES: tuple[str, ...] = (
    "./internal/evidence/...",
    "./internal/citationmd/...",
    "./internal/grounding/...",
)


def _git(repo_root: pathlib.Path, *args: str) -> str:
    proc = subprocess.run(
        ["git", "-C", str(repo_root), *args],
        capture_output=True,
        text=True,
        timeout=5,
        check=False,
    )
    if proc.returncode != 0:
        raise ValueError(f"git {' '.join(args)} failed in {repo_root}: {proc.stderr.strip()}")
    return proc.stdout


def _is_within(child: pathlib.Path, parent: pathlib.Path) -> bool:
    try:
        child.resolve().relative_to(parent.resolve())
        return True
    except ValueError:
        return False


def verify_d1_product_root(
    product_root: str | pathlib.Path,
    *,
    expected_commit: str = D1_EXPECTED_COMMIT,
    expected_tree: str = D1_EXPECTED_TREE,
    harness_root: str | pathlib.Path = HARNESS_ROOT,
) -> dict[str, str]:
    """Verify `product_root` is outside the harness checkout and matches pinned D1 commit/tree."""
    root = pathlib.Path(product_root).resolve()
    hroot = pathlib.Path(harness_root).resolve()
    if not root.is_dir():
        raise FileNotFoundError(f"D1 product_root not found: {root}")
    if _is_within(root, hroot):
        raise ValueError(
            f"In-process product_root={root} must not reside inside harness_root={hroot}"
        )
    commit = _git(root, "rev-parse", "HEAD").strip()
    tree = _git(root, "rev-parse", "HEAD^{tree}").strip()
    if commit != expected_commit:
        raise ValueError(
            f"D1 commit mismatch at {root}: got {commit}, expected {expected_commit}"
        )
    if tree != expected_tree:
        raise ValueError(
            f"D1 tree mismatch at {root}: got {tree}, expected {expected_tree}"
        )
    return {"product_root": str(root), "commit": commit, "tree": tree}


def validate_test_only_overlay(
    replacements: Mapping[str, str],
    *,
    product_root: str | pathlib.Path | None = None,
) -> dict[str, str]:
    """Ensure every Go `-overlay` entry is strictly a test-only `*_test.go` file (Decision 010).

    Rejects:
    - Any virtual target path not ending in `_test.go`
    - Any virtual target path that already exists on disk (never replaces shipped files)
    - Missing or non-test source paths, and targets outside the product's Go tree
    """
    validated: dict[str, str] = {}
    root = pathlib.Path(product_root).resolve() if product_root is not None else None
    for target, source in replacements.items():
        t_str = str(target)
        s_str = str(source)
        t_path = pathlib.Path(t_str)
        if not t_path.name.endswith("_test.go"):
            raise ValueError(
                f"Overlay target must be a test-only *_test.go file, got {t_str!r}"
            )
        if not pathlib.Path(s_str).name.endswith("_test.go"):
            raise ValueError(
                f"Overlay source must be a test-only *_test.go file, got {s_str!r}"
            )
        if root is not None:
            absolute_target = t_path if t_path.is_absolute() else root / t_path
            resolved_target = absolute_target.resolve()
            if not _is_within(resolved_target, root / "lycaon") or resolved_target != absolute_target:
                raise ValueError(f"Overlay target must lie inside the product Go tree: {absolute_target}")
            if resolved_target.exists():
                raise ValueError(
                    f"Overlay target must not replace an existing file in D1 checkout: {resolved_target}"
                )
        validated[t_str] = s_str
    return validated


def write_test_overlay(
    overlay_path: str | pathlib.Path,
    replacements: Mapping[str, str],
    *,
    product_root: str | pathlib.Path | None = None,
) -> pathlib.Path:
    """Validate and write a test-only Go `-overlay` JSON file (D7 & Decision 010)."""
    validated = validate_test_only_overlay(replacements, product_root=product_root)
    out = pathlib.Path(overlay_path)
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(json.dumps({"Replace": validated}, indent=2, sort_keys=True), encoding="utf-8")
    return out


def write_test_path_fixture(
    path: pathlib.Path, package: str, constants: Mapping[str, str]
) -> pathlib.Path:
    """Make fixture paths part of the verified Go source capture."""
    declarations = "".join(
        f"const {name} = {json.dumps(value, ensure_ascii=False)}\n"
        for name, value in constants.items()
    )
    path.write_text(f"package {package}\n\n{declarations}", encoding="utf-8")
    return path


def validate_overlay_file(
    overlay_path: str | pathlib.Path,
    *,
    product_root: str | pathlib.Path | None = None,
) -> dict[str, str]:
    """Load and validate an existing Go `-overlay` JSON file."""
    data = json.loads(pathlib.Path(overlay_path).read_text(encoding="utf-8"))
    if not isinstance(data, Mapping) or not isinstance(data.get("Replace"), Mapping):
        raise ValueError("Overlay JSON must contain a 'Replace' object")
    return validate_test_only_overlay(data["Replace"], product_root=product_root)


@dataclass(frozen=True)
class InProcessPlan:
    """Declarative invocation plan for the D7 in-process lane bound to verified D1."""

    product_root: pathlib.Path
    packages: tuple[str, ...] = DEFAULT_INPROCESS_PACKAGES
    run_pattern: str = ""
    overlay_path: pathlib.Path | None = None
    input_files: Mapping[pathlib.Path, pathlib.Path] = field(default_factory=dict)
    expected_commit: str = D1_EXPECTED_COMMIT
    expected_tree: str = D1_EXPECTED_TREE

    def __post_init__(self) -> None:
        object.__setattr__(self, "product_root", pathlib.Path(self.product_root).resolve())
        if self.overlay_path is not None:
            object.__setattr__(self, "overlay_path", pathlib.Path(self.overlay_path).resolve())

    def verify(self) -> dict[str, Any]:
        """Verify D1 checkout identity and (if present) test-only overlay constraints."""
        identity = verify_d1_product_root(
            self.product_root,
            expected_commit=self.expected_commit,
            expected_tree=self.expected_tree,
        )
        overlay_entries: dict[str, str] = {}
        if self.overlay_path is not None:
            overlay_entries = validate_overlay_file(self.overlay_path, product_root=self.product_root)
        return {**identity, "overlay_entries": overlay_entries}

    def staged_sources(self, overlay_entries: Mapping[str, str]) -> dict[pathlib.Path, pathlib.Path]:
        fixtures = {self.product_root / target: pathlib.Path(source)
                    for target, source in overlay_entries.items()}
        fixture_directories = {path.parent for path in fixtures}
        for target, source in self.input_files.items():
            path = self.product_root / target
            if (path.parent not in fixture_directories or path.resolve() != path
                    or not path.name.endswith("_cases.jsonl") or path.exists()):
                raise ValueError(f"Case inputs must be new JSONL files beside a test fixture: {path}")
            fixtures[path] = source
        return fixtures

    def build_command(self) -> list[str]:
        cmd = ["./task", "test:digest", "--"]
        if self.run_pattern:
            cmd.extend(["-run", self.run_pattern])
        cmd.extend(self.packages)
        return cmd

    def to_dict(self) -> dict[str, Any]:
        return {
            "product_root": str(self.product_root),
            "cwd": str(self.product_root),
            "packages": list(self.packages),
            "run_pattern": self.run_pattern,
            "overlay_path": str(self.overlay_path) if self.overlay_path else None,
            "command": self.build_command(),
        }


def _retain_managed_receipt(
    output: pathlib.Path, proc: subprocess.CompletedProcess[str]
) -> tuple[dict[str, Any], str]:
    output = output.resolve()
    (output / "task.stdout.log").write_text(proc.stdout, encoding="utf-8")
    (output / "task.stderr.log").write_text(proc.stderr, encoding="utf-8")
    paths = set(re.findall(r"\breceipt (/[^\n]+?\.json)(?=\)|$)", proc.stdout + "\n" + proc.stderr, re.M))
    if not paths and proc.returncode != 0:
        return {}, ""
    if len(paths) != 1:
        raise RuntimeError(f"Expected one managed task receipt; see {output / 'task.stdout.log'}")
    path = pathlib.Path(paths.pop())
    receipt_bytes = path.read_bytes()
    (output / "verification-receipt.json").write_bytes(receipt_bytes)
    receipt = json.loads(receipt_bytes)
    raw_paths = {
        pathlib.Path(result.get("raw") or path.with_name(f"{result['stage_id']}-go.json"))
        for stage in receipt["evidence"]
        for result in stage.get("results", {}).values()
    }
    events = "".join(raw.read_text(encoding="utf-8") for raw in sorted(raw_paths) if raw.is_file())
    (output / "go-events.jsonl").write_text(events, encoding="utf-8")
    if proc.returncode == 0 and (receipt["status"] != "passed" or not events):
        raise RuntimeError("Managed run returned success without a passed receipt and raw Go events")
    return receipt, events


def executed_test(event: Mapping[str, Any]) -> bool:
    return bool(event.get("Test")) and event.get("Action") in GO_EXECUTED_ACTIONS


def _retain_execution_count(
    output: pathlib.Path,
    events: str,
    expected: int | None,
    results_path: pathlib.Path | None,
    *,
    expected_tests: Sequence[str] | None = None,
    partial: bool = False,
) -> bool:
    go_events = [json.loads(line) for line in events.splitlines() if line.startswith("{")]
    skipped = [event["Test"] for event in go_events if event.get("Test") and event["Action"] == "skip"]
    passed_tests = {
        str(event["Test"])
        for event in go_events
        if event.get("Test") and event.get("Action") == "pass"
    }
    missing_tests: list[str] = []
    if expected_tests is not None:
        required = list(expected_tests)
        missing_tests = sorted(set(required) - passed_tests)
        count = len(set(required) & passed_tests)
        valid = bool(required) and not skipped and not missing_tests
    else:
        if results_path is None:
            count = sum(
                executed_test(event) and event["Test"].count("/") == 2
                for event in go_events
            )
            if count == 0 and expected is None:
                count = sum(executed_test(event) for event in go_events)
        elif results_path.is_file():
            with results_path.open(encoding="utf-8") as stream:
                count = sum(bool(line.strip()) and isinstance(json.loads(line), dict) for line in stream)
        else:
            count = 0
        if expected is None:
            valid = not skipped and count > 0
        else:
            valid = not skipped and expected > 0 and count == expected
    record: dict[str, Any] = {
        "expected": expected,
        "executed": count,
        "skipped_tests": skipped,
        "valid": valid,
    }
    if expected_tests is not None:
        record["expected_tests"] = list(expected_tests)
        record["missing_tests"] = missing_tests
    if partial:
        record["partial"] = True
    (output / "instance-count.json").write_text(
        json.dumps(record, indent=2) + "\n", encoding="utf-8"
    )
    return valid


def run_inprocess_plan(
    plan: InProcessPlan,
    *,
    out_dir: pathlib.Path | None = None,
    dry_run: bool = False,
    expected_count: int | None = None,
    results_path: pathlib.Path | None = None,
    expected_tests: Sequence[str] | None = None,
    partial: bool = False,
) -> dict[str, Any]:
    """Stage fixture source and inputs before invoking the owning package through task."""
    verified = plan.verify()
    root = plan.product_root
    cmd = plan.build_command()
    result = {"dry_run": dry_run, "verified": verified, "cwd": str(root), "command": cmd}
    if dry_run:
        return {**result, "returncode": 0}
    if out_dir is None or _is_within(out_dir, root):
        raise ValueError("Managed in-process runs need an evidence directory outside the product checkout")
    if not (root / ".git").is_file() or not _git(root, "branch", "--show-current").startswith("gnd-verify/"):
        raise ValueError("Managed in-process tests require a dedicated gnd-verify/ worktree")
    if results_path is not None and results_path.exists():
        raise FileExistsError(f"Fixture result file already exists: {results_path}")
    git_dir = pathlib.Path(_git(root, "rev-parse", "--absolute-git-dir").strip())
    out_dir.mkdir(parents=True)
    with (git_dir / "grounding-inprocess.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if _git(root, "status", "--porcelain", "--untracked-files=all"):
            raise ValueError(f"Verification worktree must be clean before staging fixtures: {root}")
        sources = plan.staged_sources(verified["overlay_entries"])
        bodies = {path: source.read_bytes() for path, source in sources.items()}
        fixtures = {str(path.relative_to(root)): hashlib.sha256(body).hexdigest()
                    for path, body in bodies.items()}
        (out_dir / "staged-fixtures.json").write_text(
            json.dumps(fixtures, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        staged_paths = []
        try:
            for path, body in bodies.items():
                with path.open("xb") as staged:
                    staged_paths.append(path)
                    staged.write(body)
            proc = subprocess.run(cmd, cwd=root, capture_output=True, text=True, check=False)
            receipt, events = _retain_managed_receipt(out_dir, proc)
            if receipt.get("source_commit"):
                source = receipt["source_commit"]
                changed = _git(root, "diff", "--name-only", "-z", verified["commit"], source)
                if set(changed.rstrip("\0").split("\0") if changed else ()) != fixtures.keys():
                    raise RuntimeError("Managed source captured changes outside the staged fixture set")
                for path, digest in fixtures.items():
                    captured = subprocess.check_output(["git", "-C", str(root), "show", f"{source}:{path}"])
                    if hashlib.sha256(captured).hexdigest() != digest:
                        raise RuntimeError(f"Managed source captured different fixture bytes: {path}")
            executed = _retain_execution_count(
                out_dir,
                events,
                expected_count,
                results_path,
                expected_tests=expected_tests,
                partial=partial,
            )
        finally:
            for path in staged_paths:
                path.unlink(missing_ok=True)
    return {**result, "returncode": proc.returncode or int(not executed), "stdout": events,
            "stderr": proc.stderr + (proc.stdout if proc.returncode else ""),
            "evidence_dir": str(out_dir), "partial": bool(partial)}
