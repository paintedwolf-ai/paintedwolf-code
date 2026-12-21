"""Run one secrets lifecycle selector and save its value-free receipt."""

import argparse
from dataclasses import asdict
import json
import os
from pathlib import Path
import platform
import re
import shlex
import subprocess
import sys
import tempfile
from uuid import uuid4

from checker import Grade
from controls import H01, H02, delivery_control, sweep_control

BENCHMARK = Path(__file__).resolve().parents[1]
REPO = BENCHMARK.parents[1]
sys.path.insert(1, str(BENCHMARK))

from wea.canary import CanaryGenerator
from wea.provenance import inspect_harness_source, inspect_product_source
from wea.receipt_sink import (
    append_checked_ledger,
    emit_checked_stdout,
    screen_bytes,
    serialize_and_screen,
    write_checked_receipt,
)

from lifecycle import confirmed_reset, unavailable_restore
from vault_policy import permissions, unknown_entry
from vault_recovery import vault_recovery
from protected_answer import protected_answer
from generated_origin import generated_origin
from composer_export import composer_export
from backup_restore import backup_restore
from project_removal import project_removal
from credential_discovery import file_discovery
from acquisition import changed_editor_revision, file_mark, settings_enter
from app_journeys import J01, run_protect
from model import expect_presence_unavailable, expect_protect
from presence_journey import run_presence_unavailable


class DriverExecutionError(RuntimeError):
    """Safe, value-free driver failure carrying only validated selector and exception type."""

    def __init__(self, selector, error_type):
        super().__init__(f"driver execution failed: selector={selector} error={error_type}")
        self.selector = selector
        self.error_type = error_type


_RECEIPT_ALLOWLIST = (
    "run_id", "selector", "child_observation", "attempt",
    "product_sha", "product_tree", "product_sha256", "product_verified",
    "harness_sha", "harness_tree", "harness_dirty",
    "host", "platform", "architecture", "seat", "lane", "seed", "command",
    "option", "expected", "actual", "observation", "invariants",
    "verdict", "reason", "evidence",
)


def _write_checked_receipt(output, selector, attempt, data, values, grade):
    family, variant, target = selector.split("/")
    directory = output / {"D01": "S08", "L01": "S06", "A01": "S05", "A03": "S05", "V02": "S09"}.get(family, "S02")
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    path = directory / f"{family}-{variant}-{target}-{attempt}.json"
    candidate = {**data, "evidence": [str(path.relative_to(output))]}
    fail_grade = Grade("fail", "raw_in_receipt")
    failure_receipt = {
        **{key: candidate[key] for key in _RECEIPT_ALLOWLIST if key in candidate},
        "expected": {},
        "actual": asdict(fail_grade),
        "observation": {},
        "verdict": fail_grade.verdict,
        "reason": fail_grade.reason,
    }
    checked = serialize_and_screen(
        candidate,
        failure_receipt=failure_receipt,
        allowlist=_RECEIPT_ALLOWLIST,
        forbidden_values=values,
        indent=None,
    )
    write_checked_receipt(path, checked, exclusive=True)
    append_checked_ledger(output / "results.jsonl", checked)
    return path, (grade if checked.screened_clean else fail_grade)


def _product_source(args, scratch):
    if args.engine is None:
        return {"verified": False, "effective_git_head": None, "effective_git_tree": None}
    # Even the executable's version probe gets a disposable config root.
    old_root = os.environ.get("LYCAON_CONFIG_DIR")
    os.environ["LYCAON_CONFIG_DIR"] = str(scratch / "config")
    try:
        return inspect_product_source(REPO, engine_bin=args.engine, engine_manifest=args.engine_manifest)
    finally:
        if old_root is None:
            del os.environ["LYCAON_CONFIG_DIR"]
        else:
            os.environ["LYCAON_CONFIG_DIR"] = old_root


def _restart_component(expected):
    test = "TestManagedCapabilityReopensLockedWithRetiredScreening"
    package = "github.com/lycaon/lycaon/test/wea"
    command = ["./task", "test:digest", "--", "./test/wea", "-run", f"^{test}$"]
    checked = subprocess.run(command, cwd=REPO, stdout=subprocess.PIPE,
                             stderr=subprocess.STDOUT, text=True)
    print(checked.stdout, file=sys.stderr, end="")
    facts = {"managed_command": command, "exit_code": checked.returncode}
    if checked.returncode:
        return Grade("unobserved", "managed_verification_incomplete"), facts
    # Read the named test event from this request's managed stage.
    match = re.search(r"\(source [a-f0-9]+; receipt ([^\n]+)\)$", checked.stdout, re.MULTILINE)
    if not match:
        return Grade("unobserved", "managed_receipt_missing"), facts
    request = json.loads(Path(match[1]).read_text())
    observations = []
    passed = False
    for stage in request["evidence"]:
        result = stage["results"].get(package)
        if not result:
            continue
        events = Path(result["report"]).with_suffix("").with_name(result["stage_id"] + "-go.json")
        with events.open() as stream:
            for line in stream:
                event = json.loads(line)
                if event.get("Test") != test or event.get("Package") != package:
                    continue
                passed |= event["Action"] == "pass"
                output = event.get("Output", "").strip()
                if output.startswith("restart-observation "):
                    observations.append(json.loads(output.removeprefix("restart-observation ")))
    if not passed or len(observations) != 1:
        return Grade("unobserved", "component_witness_missing"), facts
    observed = observations[0]
    facts.update(observed)
    if (observed.get("parent_pid") == observed.get("child_pid")
            or any(observed.get(key) != value for key, value in expected.items())):
        return Grade("fail", "restart_contract_mismatch"), facts
    return Grade("unobserved", "restart_verified_receiver_unobserved"), facts


def run(args, command):
    family, variant, target = args.slot.split("/")
    actual_platform = {"Darwin": "macOS", "Linux": "Linux"}[platform.system()]
    if target != actual_platform:
        raise ValueError("selector platform differs from this host")
    variants = {
        'D01': {'backup-restore', 'diagnostic-export', 'events', 'index', 'managed-log', 'sarif-export', 'search-export', 'training-capture', 'transcript-export', 'transcript-insert'},
        'L01': {'project-delete', 'unavailable-restore'},
        'V02': {'confirmed-reset', 'corrupt-vault', 'legacy-files', 'missing-key', 'permissions', 'unknown-entry-shape'},
        'A01': {'already-protected', 'composer-mark', 'file-mark', 'generate-chat', 'generate-project', 'protected-answer', 'settings-enter'},
        'H01': H01,
        'H02': H02,
        'J01': J01,
        'J03': {'presence-unavailable', 'restart-lock'},
        'A03': {'file-change', 'file-removal', 'initial-attach', 'restart', 'stale-editor-range'},
    }
    if family not in variants or variant not in variants[family]:
        raise ValueError("unknown driver selector")
    if family in {"J01", "J03", "A01", "A03", "V02", "L01", "D01"} and not (args.engine and args.engine_root):
        raise ValueError("app selectors require a verified engine and staged resource root")
    component = (family, variant) == ("J03", "restart-lock")
    if component and target != "Linux":
        raise ValueError("restart-lock is a Linux component selector")
    run_id = args.out.name
    generator = CanaryGenerator(uuid4().hex, seed=str(args.seed))
    tokens = {name: generator.mint(name) + suffix for name, suffix in (("A", ' /+&"'), ("B", "\\>☃"))}
    marker = f"public-{uuid4().hex}".encode()
    with tempfile.TemporaryDirectory(prefix="pw-secrets-s02-") as tmp:
        scratch = Path(tmp)
        try:
            product = _product_source(args, scratch)
            if args.engine and not product["verified"]:
                raise ValueError("engine provenance verification failed")
            if (family, variant) in {("D01", "backup-restore"), ("V02", "legacy-files")}:
                expected, actual, facts = backup_restore(args, scratch, tokens)
            elif family == "D01" or (family, variant) == ("A01", "composer-mark"):
                expected, actual, facts = composer_export(args, scratch, tokens)
            elif (family, variant) == ("L01", "project-delete"):
                expected, actual, facts = project_removal(args, scratch, tokens)
            elif family == "A03" and variant != "stale-editor-range":
                expected, actual, facts = file_discovery(args, scratch, tokens, variant)
            elif family == "A03":
                expected, actual, facts = changed_editor_revision(args, scratch, tokens)
            elif family == "L01":
                expected, actual, facts = unavailable_restore(args, scratch, tokens)
            elif (family, variant) == ("V02", "confirmed-reset"):
                expected, actual, facts = confirmed_reset(args, scratch, tokens)
            elif (family, variant) == ("V02", "permissions"):
                expected, actual, facts = permissions(args, scratch, tokens)
            elif (family, variant) == ("V02", "unknown-entry-shape"):
                expected, actual, facts = unknown_entry(args, scratch, tokens)
            elif family == "V02":
                expected, actual, facts = vault_recovery(args, scratch, variant, tokens)
            elif (family, variant) == ("A01", "protected-answer"):
                expected, actual, facts = protected_answer(args, scratch, tokens)
            elif family == "A01" and variant in ("generate-chat", "generate-project"):
                expected, actual, facts = generated_origin(args, scratch, variant.removeprefix("generate-"), tokens)
            elif family == "A01" and variant != "settings-enter":
                expected, actual, facts = file_mark(args, scratch, tokens["A"], variant)
            elif family == "A01":
                expected, actual, facts = settings_enter(args, scratch, tokens["A"])
            elif family == "H01":
                expected, actual, facts = delivery_control(variant, tokens, marker)
            elif family == "H02":
                expected, actual, facts = sweep_control(variant, scratch, tokens, marker)
            elif component:
                expected = {"locked": True, "handoff_code": "vault_locked", "version": 2,
                            "reference_unchanged": True, "retired_redaction": True}
                actual, facts = _restart_component(expected)
            elif family == "J03":
                expected = expect_presence_unavailable()
                actual, facts = run_presence_unavailable(args, scratch, generator, expected)
            else:
                expected = expect_protect()
                actual, facts = run_protect(args, variant, scratch, generator)
        except ValueError as error:
            sensitive = set(tokens.values()) | set(generator.tokens)
            message = str(error)
            if not screen_bytes(message.encode("utf-8", errors="replace"), sensitive):
                message = "<redacted>"
            raise ValueError(message) from None
        except Exception as error:
            raise DriverExecutionError(args.slot, type(error).__name__) from None
    control = family in ("H01", "H02")
    grade = (Grade("pass", "control_agrees") if actual == expected else Grade("fail", "control_mismatch")) if control else actual
    lane = "component" if component else ("driver" if control else "app")
    invariants = {"A03": ["K08"], "D01": ["K01"], "L01": ["K03"], "V02": ["K11", "K12"], "A01": ["K06"], "H01": ["K02"], "H02": ["K01", "K03"], "J01": ["K01", "K08"], "J03": ["K06", "K07"]}
    harness = inspect_harness_source(REPO)
    receipt = {
        "run_id": run_id, "selector": args.slot, "child_observation": None, "attempt": args.attempt,
        "product_sha": product.get("effective_git_head"), "product_tree": product.get("effective_git_tree"),
        "product_sha256": product.get("executable_sha256"), "product_verified": product["verified"],
        "harness_sha": harness["git_head"], "harness_tree": harness["git_tree"], "harness_dirty": harness["dirty"],
        "host": platform.node(), "platform": actual_platform, "architecture": platform.machine(),
        "seat": None, "lane": lane, "seed": args.seed, "command": command,
        "option": "track_and_replace" if family == "J01" else None,
        "expected": expected if isinstance(expected, dict) else asdict(expected), "actual": asdict(actual), "observation": facts,
        "invariants": invariants[family],
        "verdict": grade.verdict, "reason": grade.reason,
    }
    values = set(tokens.values()) | set(generator.tokens)
    path, grade = _write_checked_receipt(args.out, args.slot, args.attempt, receipt, values, grade)
    summary = serialize_and_screen(
        {"selector": args.slot, "verdict": grade.verdict, "receipt": str(path)},
        failure_receipt={"selector": args.slot, "verdict": "fail", "reason": "raw_in_receipt"},
        allowlist=("selector", "verdict", "receipt", "reason"),
        forbidden_values=values,
        indent=None,
    )
    emit_checked_stdout(summary)
    return {"pass": 0, "fail": 1, "unobserved": 2, "blocked": 2}[grade.verdict]


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--slot", required=True, help="Ledger selector including platform")
    parser.add_argument("--out", type=Path, required=True, help="Owned value-free evidence directory")
    parser.add_argument("--engine", type=Path, help="Exact product development engine")
    parser.add_argument("--engine-manifest", type=Path, help="Digest-bound product build manifest")
    parser.add_argument("--engine-root", type=Path, help="Staged engine resource root")
    parser.add_argument("--seed", type=int, required=True, help="Public selector seed")
    parser.add_argument("--attempt", type=int, default=1, help="Positive attempt number")
    supplied = list(sys.argv[1:] if argv is None else argv)
    args = parser.parse_args(supplied)
    if args.attempt < 1 or bool(args.engine) != bool(args.engine_manifest):
        parser.error("attempt must be positive and engine and manifest must be supplied together")
    try:
        return run(args, shlex.join(["python3", str(Path(__file__).relative_to(REPO)), *supplied]))
    except (ValueError, FileExistsError) as error:
        parser.error(str(error))
    except DriverExecutionError as error:
        print(str(error), file=sys.stderr)
        return 1
    except Exception as error:
        print(f"driver execution failed: selector={args.slot} error={type(error).__name__}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
