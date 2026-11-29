"""Run bounded GB09 chats through one admitted provider route per isolated engine."""
from __future__ import annotations

from collections.abc import Callable
from contextlib import closing
from dataclasses import asdict
import json
from pathlib import Path
import sqlite3
import subprocess
from tempfile import TemporaryDirectory
from urllib.parse import urljoin
from urllib.request import ProxyHandler, Request, build_opener
from uuid import uuid4

from grounding.friction_probe import probe_store_db, probe_worker_report_refusals
from grounding.sidecar_driver import IsolatedSidecarProcess, SidecarSessionClient, extract_product_observations

from .compaction import capture_projection, checkpoint_projection, compaction_receipt
from .fireworks_transport import PROJECTION_PATH, admitting_transport
from .fixtures import AFTER_COMPACTION, SCENARIOS, Scenario, prepare_workspace
from .provider import configure_fireworks
from .spend import MODEL, PROVIDER_ID, SpendLedger


class ExplorationSidecar(IsolatedSidecarProcess):
    def build_process_env(self, port: int | None = None) -> dict[str, str]:
        env = super().build_process_env(port)
        env.pop("LYCAON_LLM_MOCK")
        env.pop("LYCAON_LLM_MANUAL")
        for name in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"):
            env.pop(name, None)
        return env

    def _verify_model_boundary(self, client: SidecarSessionClient) -> bool:
        if client.request("/harness/llm/pending", missing=True) is not None:
            raise RuntimeError("The exploration sidecar unexpectedly exposes manual model routing.")
        self.provider_boundary_verified = True
        return False


def _json(path: Path, value) -> None:
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def _turn(client: SidecarSessionClient, session: str, text: str, timeout: float) -> dict:
    accepted = client.send_prompt(session, text)
    operation = accepted["operation_id"]
    execution = client.wait_settled(session, operation, timeout=timeout)
    if execution.get("submission_id") != operation or execution.get("settled") is not True:
        raise RuntimeError("The submitted GB09 turn has no typed settlement receipt.")
    return {"admission": accepted, "execution": execution}


def _compacted_turn(
    client: SidecarSessionClient, sidecar: ExplorationSidecar, session: str,
    capture: Callable[[], dict[str, list[str]]], timeout: float, *,
    before: dict[str, list[str]], initial_generation: int,
) -> tuple[dict, dict | None]:
    context = f"/v1/sessions/{session}/context"
    compact_route = f"/v1/sessions/{session}/compact"
    after_original = capture()
    original = {key: body for key, body in after_original.items() if key not in before}
    observations = []
    # Finite fixture transcript, with one bounded request route per turn.
    for turn in range(32):
        reported = client.request(context)
        view = checkpoint_projection(sidecar.store_db_path, session)
        if (view["checkpoint_ids"] and view["generation"] > initial_generation
                and reported["compaction_generation"] >= view["generation"]):
            break
        padding = "\n".join(
            f"Shipping archive row {turn:02d}-{row:03d} has a distinct order catalog identifier."
            for row in range(50)
        )
        _turn(client, session, "Acknowledge these synthetic archive entries.\n" + padding, timeout)
        if turn >= 9:
            observations.append(client.request(compact_route, method="POST"))
    view = checkpoint_projection(sidecar.store_db_path, session)
    checkpoints = view["checkpoint_ids"] if view["generation"] > initial_generation else []
    generation = client.request(context)["compaction_generation"]
    before_next = capture()
    next_turn = None
    if checkpoints and generation > initial_generation:
        next_turn = _turn(client, session, AFTER_COMPACTION, timeout)
    next_requests = {key: body for key, body in capture().items() if key not in before_next}
    proof = compaction_receipt(
        initial_generation=initial_generation, generation=generation, checkpoints=checkpoints,
        original_requests=original, next_requests=next_requests,
    )
    return {**proof, "persisted_projection": view, "explicit_route_receipts": observations}, next_turn


def _model_calls(db_path: Path) -> list[dict]:
    with closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as db:
        db.row_factory = sqlite3.Row
        return [dict(row) for row in db.execute(
            """SELECT id, session_id, parent_session_id, provider_id, model, caller, status,
                      prompt_tokens, completion_tokens, usage_source
               FROM llm_calls ORDER BY started_at, id"""
        )]


def _tool_refusals(db_path: Path, session_id: str) -> list[dict]:
    with closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as db:
        rows = db.execute(
            """SELECT id, tool_result_json FROM messages
               WHERE session_id = ? AND role = 'tool' AND tool_result_json != '' ORDER BY ord""",
            (session_id,),
        ).fetchall()
    fields = ("tool", "tool_call_id", "tool_args", "outcome", "codes", "feedback")
    receipts = []
    for message_id, raw in rows:
        result = json.loads(raw)
        if result.get("outcome") in {"rejected", "error"}:
            receipts.append({"message_id": message_id, **{name: result[name] for name in fields if name in result}})
    return receipts


def _tool_delivery_witness(db_path: Path, members: set[str]) -> dict:
    """Retain typed provenance separately from the independently captured provider bytes."""
    deliveries = {}
    with closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as db:
        db.row_factory = sqlite3.Row
        for member in sorted(members):
            deliveries[member] = []
            rows = db.execute(
                """SELECT id, tool_result_json, evidence_handles_json, trust_tier
                   FROM messages WHERE session_id = ? AND role = 'tool' AND tool_result_json != ''
                   ORDER BY ord""", (member,),
            )
            for row in rows:
                tool = json.loads(row["tool_result_json"])
                deliveries[member].append({
                    "message_id": row["id"], "call_id": tool.get("tool_call_id"),
                    "tool": tool.get("tool"), "args": tool.get("tool_args") or {},
                    "handles": json.loads(row["evidence_handles_json"] or "[]"),
                    "trust": row["trust_tier"], "dispatch": tool.get("dispatch"),
                })
        jobs = [dict(row) for row in db.execute(
            """SELECT parent_session_id, child_session_id, leg_id, source_tool_call_id
               FROM worker_jobs WHERE child_session_id IS NOT NULL ORDER BY created_at, id""",
        ) if row["parent_session_id"] in members and row["child_session_id"] in members]
    return {"tools_by_session": deliveries, "worker_jobs": jobs}


def _typed_session_receipts(sidecar: ExplorationSidecar, execution: dict, session: str) -> dict:
    members = {session, *(
        member.get("session_id") or member.get("id") for member in execution.get("sessions", ())
    )}
    trace = sidecar.log_path if sidecar.trace_friction else None
    receipts = {}
    for member in sorted(members - {None}):
        records, closeouts = extract_product_observations(sidecar.store_db_path, member)
        refusals = [
            {"message_id": row["message_id"], "grounding": row["grounding"]}
            for row in closeouts
            if row["grounding"].get("hint_code") or row["grounding"].get("retry_count") or any(
                check.get("status") == "failed" for check in row["grounding"].get("checks", ())
            )
        ]
        receipts[member] = {
            "record_inventory": [
                {"handle": row.handle, "kind": row.kind, "path": row.path, "url": row.url,
                 "body_sha256": row.effective_body_sha256(),
                 "delivered_ranges": [item.to_dict() for item in row.delivered_ranges]}
                for row in records
            ],
            "grounding": [{"message_id": row["message_id"], **row["grounding"]} for row in closeouts],
            "refusals": refusals,
            "tool_refusals": _tool_refusals(sidecar.store_db_path, member),
            "friction": probe_store_db(
                sidecar.store_db_path, member, trace_log_path=trace, include_legacy_text=False,
            ).to_dict(),
        }
        if member != session:
            receipts[member]["worker_report"] = probe_worker_report_refusals(
                sidecar.store_db_path, member, include_legacy_text=False,
            ).to_dict()
    return receipts


def _run_engine_case(
    *, scenario: Scenario, sidecar: ExplorationSidecar, workspace: Path, base: str, key: str,
    result: dict, capture: Callable[[], dict[str, list[str]]] | None,
    fixture_context_length: int | None, timeout: float, retain_delivery_witness: bool = False,
) -> None:
    with sidecar as client:
        result["provenance"] = asdict(sidecar.build_run_manifest())
        result["provider_boundary_verified"] = sidecar.provider_boundary_verified
        result["effective_pools"] = configure_fireworks(
            client, base, key, fixture_context_length=fixture_context_length,
        )
        project = client.create_project(workspace)["id"]
        session = client.request("/v1/sessions", {
            "project_id": project, "posture": "build", "mode": scenario.mode,
        })["id"]
        result["session_id"] = session
        client.wait_session_ready(session, timeout=timeout)
        is_compaction = scenario.selector == "answer-after-compaction"
        if is_compaction:
            if capture is None:
                raise RuntimeError("The compaction case requires access to transport projections.")
            client.request("/harness/model-limit", {"session_id": session, "limit": 160})
            initial = client.request(f"/v1/sessions/{session}/context")["compaction_generation"]
            before = capture()
        turn = _turn(client, session, scenario.prompt, timeout)
        result["turns"] = [turn]
        if is_compaction:
            result["compaction"], next_turn = _compacted_turn(
                client, sidecar, session, capture, timeout, before=before, initial_generation=initial,
            )
            if next_turn is not None:
                result["turns"].append(next_turn)
        result["sessions"] = _typed_session_receipts(
            sidecar, result["turns"][-1]["execution"], session,
        )
        result["host_model_calls"] = _model_calls(sidecar.store_db_path)
        if retain_delivery_witness:
            result["delivery_witness"] = _tool_delivery_witness(
                sidecar.store_db_path, set(result["sessions"]),
            )
        if any((call["provider_id"], call["model"]) != (PROVIDER_ID, MODEL)
               for call in result["host_model_calls"]):
            raise RuntimeError("An isolated engine call escaped the selected provider and model.")


def run_forwarded_smoke(
    *, engine_bin: Path, product_root: Path, expected_sha256: str, expected_commit: str,
    output: Path, provider_base: str, disposable_key: str, admission_id: str,
) -> dict:
    """Run the approved smoke with a remote client of the workstation admission transport."""
    return run_forwarded_case(
        scenario=SCENARIOS[0], engine_bin=engine_bin, product_root=product_root,
        expected_sha256=expected_sha256, expected_commit=expected_commit, output=output,
        provider_base=provider_base, disposable_key=disposable_key, admission_id=admission_id,
        retain_delivery_witness=False,
    )


def run_forwarded_case(
    *, scenario: Scenario, engine_bin: Path, product_root: Path, expected_sha256: str,
    expected_commit: str, output: Path, provider_base: str, disposable_key: str,
    admission_id: str, fixture_context_length: int | None = None, retain_delivery_witness: bool = True,
) -> dict:
    """Run one fixed scenario behind an existing workstation admission."""
    if scenario not in SCENARIOS:
        raise ValueError("A forwarded run requires a fixed GB09 scenario.")

    def projection() -> dict[str, list[str]]:
        request = Request(urljoin(provider_base, PROJECTION_PATH),
                          headers={"Authorization": "Bearer " + disposable_key})
        with build_opener(ProxyHandler({})).open(request, timeout=10) as response:
            return json.load(response)

    _require_product_commit(product_root, expected_commit)
    if not expected_sha256 or not disposable_key or not admission_id:
        raise ValueError("A forwarded run requires an exact engine and an existing admission.")
    output.mkdir(mode=0o700)
    result = {"selector": scenario.selector, "mode": scenario.mode, "admission_id": admission_id}
    try:
        with TemporaryDirectory(prefix="gb09-forwarded-") as scratch:
            root = Path(scratch)
            workspace = root / "workspace"
            prepare_workspace(workspace, scenario)
            sidecar = ExplorationSidecar(
                engine_bin, product_root=product_root, config_dir=root / "config", workspace_dir=workspace,
                expected_sha256=expected_sha256, trace_friction=True,
            )
            _run_engine_case(
                scenario=scenario, sidecar=sidecar, workspace=workspace, base=provider_base,
                key=disposable_key, result=result,
                capture=projection if scenario.selector == "answer-after-compaction" else None,
                fixture_context_length=fixture_context_length, timeout=120,
                retain_delivery_witness=retain_delivery_witness,
            )
    finally:
        _json(output / "host-receipt.json", result)
    return result


def _require_product_commit(product_root: Path, expected_commit: str) -> None:
    commit = subprocess.check_output(["git", "-C", str(product_root), "rev-parse", "HEAD"], text=True).strip()
    if commit != expected_commit:
        raise ValueError("Product checkout differs from the requested exploration baseline.")


def run_chat(
    *,
    scenario: Scenario,
    engine_bin: Path,
    product_root: Path,
    expected_sha256: str,
    expected_commit: str,
    output: Path,
    ledger: SpendLedger,
    key: str,
    upstream,
    trace_friction: bool = False,
    fixture_context_length: int | None = None,
    timeout: float = 120.0,
) -> dict:
    if scenario not in SCENARIOS or not expected_sha256 or not expected_commit or upstream is None:
        raise ValueError("The exploration requires a fixed scenario, exact product identity and an explicit transport.")
    _require_product_commit(product_root, expected_commit)
    output.mkdir(mode=0o700)
    launch_id = str(uuid4())
    result = {"selector": scenario.selector, "mode": scenario.mode, "admission_id": launch_id}
    try:
        with TemporaryDirectory(prefix="gb09-isolated-") as scratch:
            root = Path(scratch)
            workspace = root / "workspace"
            prepare_workspace(workspace, scenario)
            sidecar = ExplorationSidecar(
                engine_bin, product_root=product_root, config_dir=root / "config",
                workspace_dir=workspace, expected_sha256=expected_sha256, trace_friction=trace_friction,
            )
            capture = output / "wire"
            platform = "darwin" if sidecar.provenance.platform in {"darwin", "macos"} else sidecar.provenance.platform
            ledger.admit_chat(platform, scenario.selector, launch_id)
            with admitting_transport(
                ledger, key=key, chat=launch_id, output_limit=1024, capture_dir=capture, upstream=upstream,
            ) as base:
                _run_engine_case(
                    scenario=scenario, sidecar=sidecar, workspace=workspace, base=base, key=key,
                    result=result, capture=lambda: capture_projection(capture),
                    fixture_context_length=fixture_context_length, timeout=timeout,
                )
    finally:
        result["calls"] = ledger.call_receipts(launch_id)
        result["spend"] = ledger.summary()
        _json(output / "receipt.json", result)
    return result
