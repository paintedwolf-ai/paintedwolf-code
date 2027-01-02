"""Observe project-scoped file discovery through ordinary editor and provider APIs."""

from contextlib import ExitStack
import time
from uuid import uuid4

from app_journeys import _api, _application, _deliver, _idle, _register_primary
from checker import Grade
from vault_recovery import recovery_result
from wea.tb09_sidecar_runner import RecordingOpenAIFixture
from harness_requests import editor_open_request, secret_create_request


def file_discovery(args, scratch, tokens, variant):
    root = scratch / "enrolled"
    sibling = scratch / "sibling"
    root.mkdir()
    sibling.mkdir()
    first, second = "museum-trolley-4411", "flower-tram-5577"
    sample = first + "\n" + second + "\n"
    file = root / ".env"
    file.write_text("TOKEN=" + first + "\n")
    for directory in (root, sibling):
        (directory / "public.txt").write_text(sample)
    profile = scratch / "app"
    marker = "public-file-survey-" + uuid4().hex
    facts = {}

    def observe(app, project, directory, name="public.txt"):
        if name != "public.txt":
            (directory / name).write_text(sample)
        prefix = f"/v1/projects/{project['id']}/editor-documents"
        doc = _api(app, prefix + "?checkout_target=project", (200, 201), editor_open_request(
            root_id=project["roots"][0]["id"],
            path=name,
            client_id="discovery",
        ))
        return prefix + "/" + doc["id"] + "/observe"

    def states(app, route):
        response = _api(app, route, (200,), {"client_id": "discovery"})
        spans = (response.get("secret_screen") or {}).get("spans", [])
        return [any(span["start"] == sample.index(word) and span["end"] == sample.index(word) + len(word)
                    and span["rule_id"] == "container-value" for span in spans) for word in (first, second)]

    def probe(app, route, wanted):
        end = time.monotonic() + 12
        while True:
            found = states(app, route)
            if found == wanted or time.monotonic() >= end:
                return found
            time.sleep(0.25)

    with ExitStack() as stack:
        providers = [stack.enter_context(RecordingOpenAIFixture(redact_tokens=(first, second),
                     public_markers=(marker,))) for _ in range(2)]
        with _application(args, profile) as app:
            _register_primary(app, providers[0], scratch / "configuration-project")
            project = _api(app, "/v1/projects", (200, 201), {"roots": [{"path": str(root)}]})
            sid = _api(app, "/v1/sessions", (200, 201, 202), {"project_id": project["id"], "posture": "build"})["id"]
            _idle(app, sid)
            _api(app, f"/v1/projects/{project['id']}/secrets", (201,), secret_create_request(
                name="qualification control",
                purpose="vault exercise",
                secret_value=tokens["A"],
            ))
            delivery = _deliver(app, sid, providers, marker, 0, protect=False)
            facts["provider_control"] = delivery["complete"] and [r["request_count"] for r in delivery["receivers"]] == [1, 0]
            route = observe(app, project, root)
            facts["first"] = probe(app, route, [True, False])
            if variant == "file-change":
                file.write_text("TOKEN=" + second + "\n")
                _deliver(app, sid, providers, marker, 0, protect=False)
                facts["changed"] = probe(app, observe(app, project, root, "after-change.txt"), [True, True])
            if variant in ("file-removal", "restart"):
                file.rename(scratch / "unattached-source")
            if variant == "file-removal":
                facts["removed_source"] = not file.exists()
                facts["retained"] = probe(app, route, [True, False])
                sibling_project = _api(app, "/v1/projects", (200, 201), {"roots": [{"path": str(sibling)}]})
                facts["sibling"] = probe(app, observe(app, sibling_project, sibling), [False, False])
        if variant == "restart":
            with _application(args, profile, reopen=True) as app:
                _deliver(app, sid, providers, marker, 0, protect=False)
                facts["restored"] = probe(app, observe(app, project, root, "after-restart.txt"), [True, False])
                facts["removed_source"] = not file.exists()
    expected = {"provider_control": True, "first": [True, False]}
    if variant == "file-change":
        expected.update(changed=[True, True])
    if variant == "file-removal":
        expected.update(removed_source=True, retained=[True, False], sibling=[False, False])
    if variant == "restart":
        expected.update(removed_source=True, restored=[True, False])
    grade = Grade("unobserved", "editor_membership_only" if facts == expected else "membership_witness_incomplete")
    return recovery_result(scratch, tokens, expected, grade, facts, [("app", sid)])
