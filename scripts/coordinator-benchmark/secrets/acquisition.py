"""Settings and editor acquisition through disposable sidecars."""

from dataclasses import asdict
from hashlib import sha256
import json
from uuid import uuid4

from app_journeys import capability_metadata, _api, _application
from checker import Grade
from sweep import Receiver, Writer, inspect
from wea.runner import _open_session
from wea.tb09_sidecar_runner import _spawn_sidecar
from harness_requests import editor_content_request, editor_open_request, secret_create_request


def settings_enter(args, scratch, value):
    marker = "public-settings-" + uuid4().hex
    project = scratch / "project"
    project.mkdir()
    profile = scratch / "app"
    app = _spawn_sidecar(profile, engine_bin=args.engine, engine_manifest=args.engine_manifest,
                         engine_root=args.engine_root)
    expected = {"origin": "settings_entered", "scope": "project", "custody": "person", "version": 1}
    facts = {}
    try:
        app.ready()
        session, project_id, _ = _open_session(app, project)
        route = f"/v1/projects/{project_id}/secrets"
        created = _api(app, route, (200, 201), secret_create_request(
            name=marker,
            purpose="local settings qualification",
            secret_value=value,
        ))
        response = _api(app, route, (200,))
        listed = [c for c in response.get("secrets", []) if c.get("name") == marker]
        facts["create_metadata"] = capability_metadata(created, include_version=True)
        facts["list_count"] = len(listed)
        facts["same_reference"] = bool(created.get("reference") and len(listed) == 1
                                       and listed[0].get("reference") == created["reference"])
        facts["list_metadata"] = capability_metadata(listed[0], include_version=True) if len(listed) == 1 else {}
    finally:
        app.close(cleanup=False)

    writers = [
        Writer("sqlite", profile / "store.db", marker.encode()),
        Writer("sidecar_log", profile / "sidecar.log", session.encode()),
        Writer("vault_ciphertext", profile / "config/credential-vault.age", b"age-encryption.org/v1"),
    ]
    api = [Receiver(name, json.dumps(body).encode(), marker.encode(), frozenset())
           for name, body in (("create_response", created), ("list_response", response))]
    grade, sweep = inspect(scratch, {"A": value}, writers, api,
                           required={w.name for w in writers} | {r.name for r in api})
    facts["sweep"] = sweep
    facts["sweep_grade"] = asdict(grade)
    if grade.verdict != "fail" and (facts["create_metadata"] != expected
            or facts["list_metadata"] != expected or not facts["same_reference"]):
        grade = Grade("fail", "settings_metadata_mismatch")
    return expected, grade, facts


def file_mark(args, scratch, value, variant):
    project = scratch / "project"
    project.mkdir()
    source = project / "public-note.txt"
    prefix = "Public café 雪 | "
    selected = "été-" + value + "-雪"
    source.write_text(prefix + selected + " | public end\n", encoding="utf-8")
    before = sha256(source.read_bytes()).digest()
    with _application(args, scratch / "app") as app:
        session, project_id, root = _open_session(app, project)
        base = f"/v1/projects/{project_id}"
        document = _api(app, base + "/editor-documents?checkout_target=project", (201,), editor_open_request(
            root_id=root,
            path=source.name,
            client_id="qualification-editor",
        ))
        route = base + "/editor-documents/" + document["id"]
        selected_range = {"revision": document["revision"], "start": len(prefix),
                          "end": len(prefix) + len(selected), "trim": False}
        request = {"range": selected_range, "name": "Qualification note",
                   "purpose": "Local editor fixture", "operation_id": str(uuid4())}
        created = _api(app, route + "/secret-spans/mark", (200,), request)
        reference = created["reference"]

        def selected_span_is_tracked():
            view = _api(app, route + "/observe", (200,), {"client_id": "qualification-editor"})
            screen = view.get("secret_screen") or {}
            return screen.get("screened_revision") == document["revision"] and any(
                span.get("state") == "tracked" and span.get("reference") == reference
                and span.get("start") == selected_range["start"] and span.get("end") == selected_range["end"]
                for span in screen.get("spans", [])
            )

        expected = {"origin": "file_marked", "scope": "project", "custody": "file",
                    "file_unchanged": True, "exact_tracked_range": True}
        facts = capability_metadata(created, include_version=False)
        app.wait_for(selected_span_is_tracked, "editor tracked range", session, timeout=20)
        facts["exact_tracked_range"] = True
        if variant == "already-protected":
            preview = _api(app, route + "/secret-spans/preview", (200,), selected_range)
            earlier = _api(app, base + "/secrets", (200,))["secrets"]
            refusal = _api(app, route + "/secret-spans/mark", (400,), dict(request, operation_id=str(uuid4())))
            later = _api(app, base + "/secrets", (200,))["secrets"]
            expected.update(eligible=False, reason="already_protected", single_reference=True, refusal_value_free=True)
            facts.update(eligible=preview.get("eligible"), reason=preview.get("reason"),
                         single_reference=all([item["reference"] for item in group] == [reference] for group in (earlier, later)),
                         refusal_value_free=value not in json.dumps(refusal, ensure_ascii=False))
    facts["file_unchanged"] = sha256(source.read_bytes()).digest() == before
    grade = Grade("pass", "editor_mark_verified") if facts == expected else Grade("fail", "editor_mark_mismatch")
    return expected, grade, facts


def changed_editor_revision(args, scratch, tokens):
    from vault_recovery import recovery_result

    project = scratch / "editor-project"
    project.mkdir()
    source = project / "public.txt"
    original = "préface First public selection\n"
    changed = "changed Second public selection\n"
    source.write_text(original, encoding="utf-8")
    with _application(args, scratch / "app") as app:
        session, project_id, root = _open_session(app, project)
        base = f"/v1/projects/{project_id}"
        control = _api(app, base + "/secrets", (201,), secret_create_request(
            name="qualification control",
            purpose="exercise vault",
            secret_value=tokens["A"],
        ))
        client = "revision-editor"
        doc = _api(app, base + "/editor-documents?checkout_target=project", (201,), editor_open_request(
            root_id=root,
            path=source.name,
            client_id=client,
        ))
        route = base + "/editor-documents/" + doc["id"]
        updated = _api(app, route, (200,), editor_content_request(
            client_id=client, operation_id=str(uuid4()), expected_revision=doc["revision"], content=changed, eol="lf",
        ), method="PUT")
        start = original.index("First")
        refusal = _api(app, route + "/secret-spans/mark", (409,), {
            "operation_id": str(uuid4()), "name": "old selection", "purpose": "public selection",
            "range": {"revision": doc["revision"], "start": start, "end": start + len("First"), "trim": False},
        })
        items = _api(app, base + "/secrets", (200,))["secrets"]
        facts = {"newer_revision": updated.get("revision", 0) > doc["revision"],
                 "refused": refusal.get("code") == "editor_revision_conflict",
                 "only_control_remains": [i["reference"] for i in items] == [control["reference"]],
                 "disk_preserved": source.read_text(encoding="utf-8") == original}
    expected = dict.fromkeys(facts, True)
    grade = Grade("pass", "obsolete_range_refused") if facts == expected else Grade("fail", "revision_mismatch")
    return recovery_result(scratch, tokens, expected, grade, facts, [("app", session)])
