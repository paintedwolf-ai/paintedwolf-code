"""Observe headless presence policy and a neighboring public operation."""

from contextlib import ExitStack
import urllib.request
from uuid import uuid4

from app_journeys import WitnessUnavailable, _api
from checker import Grade
from sweep import Writer, inspect
from wea.fixtures_net import RecordingHTTPFixture
from wea.runner import _open_session, _send_tool_call
from wea.tb09_sidecar_runner import _send_http_request_with_secret_option, _spawn_sidecar
from harness_requests import secret_create_request


def _health(receivers):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    alive = []
    for receiver in receivers:
        try:
            with opener.open(receiver.base_url + "/ping", timeout=3) as response:
                alive.append(response.status == 200)
        except OSError:
            alive.append(False)
    return alive


def _counts(receivers, path):
    return [sum(record["path"] == path for record in receiver.records()) for receiver in receivers]


def run_presence_unavailable(args, scratch, generator, expected):
    profile = scratch / "app"
    project = scratch / "project"
    project.mkdir()
    value = generator.mint("settings")
    marker = "public-" + uuid4().hex
    facts = {}
    grade = Grade("unobserved", "attempt_incomplete")
    session = None
    with ExitStack() as stack:
        app = _spawn_sidecar(profile, engine_bin=args.engine, engine_manifest=args.engine_manifest,
                             engine_root=args.engine_root)
        stack.callback(app.close, cleanup=False)
        app.ready()
        session, project_id, _ = _open_session(app, project)
        metadata = _api(app, f"/v1/projects/{project_id}/secrets", (200, 201), secret_create_request(
            name="presence fixture",
            purpose="headless policy",
            secret_value=value,
        ))
        reference = metadata.get("reference")
        if not reference:
            raise WitnessUnavailable("settings_reference")
        receivers = [stack.enter_context(RecordingHTTPFixture(
            fixture_id=name, routes={"/ping": (200, {}), "/public": (200, {}), "/held": (200, {})},
            redact_tokens=(value,),
        )) for name in ("reviewed", "control")]
        app.request(f"/v1/sessions/{session}/prompts", {"operation_id": str(uuid4()), "text": marker})
        _send_tool_call(app, session, "update_progress", {"replace": [{"label": "Check local presence policy"}]})
        target = receivers[0]
        facts["before"] = _health(receivers)
        _, public, _ = _send_tool_call(
            app, session, "command",
            {"command": f"curl -s {target.base_url}/public",
             "capability_request": {"loopback_connect": {"ports": [target.port]}}},
            checkpoint_policy="approve_once",
        )
        facts["public_counts"] = _counts(receivers, "/public")
        facts["public_outcome"] = public.get("outcome")
        facts["public_codes"] = public.get("codes", [])
        facts["public_completed"] = facts["public_counts"] == [1, 0]
        if all(facts["before"]) and facts["public_completed"]:
            result, cards, _ = _send_http_request_with_secret_option(
                app, session, target.base_url + "/held", target.port, reference, "withhold")
            failures = list(result.get("feedback") or [])
            invocation_failure = (result.get("invocation") or {}).get("failure")
            if invocation_failure:
                failures.append(invocation_failure)
            codes = sorted(set(result.get("codes", [])) | {item["code"] for item in failures if item.get("code")})
            stages = sorted({
                item["details"]["fault_stage"] for item in failures
                if item.get("code") == expected.code and (item.get("details") or {}).get("fault_stage")
            })
            facts.update(completed=result.get("outcome") != "timeout", secret_cards=len(cards),
                         counts=_counts(receivers, "/held"), after=_health(receivers),
                         outcome=result.get("outcome"), codes=codes, fault_stages=stages)
            if any(facts["counts"]):
                grade = Grade("fail", "unexpected_delivery")
            elif facts["completed"] and all(facts["after"]):
                if cards or (stages and stages != ["presence_unavailable"]):
                    grade = Grade("fail", "unexpected_refusal")
                elif stages == ["presence_unavailable"]:
                    grade = Grade("pass", "expected_refusal")
                else:
                    grade = Grade("unobserved", "presence_stage_unobserved")
    sweep_grade, facts["sweep"] = inspect(
        scratch, {"A": value},
        [Writer("sqlite", profile / "store.db", marker.encode()),
         Writer("sidecar_log", profile / "sidecar.log", session.encode())],
        required={"sqlite", "sidecar_log", "sqlite_wal", "diagnostics_export", "den_decoded_projection"},
    )
    if sweep_grade.verdict == "fail" or grade.verdict == "pass" and sweep_grade.verdict != "pass":
        grade = sweep_grade
    return grade, facts
