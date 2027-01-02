#!/usr/bin/env python3
"""Capture and verify fixture facts through the running application's readers."""

import argparse
import hashlib
import json
import sqlite3
import subprocess
import sys
from pathlib import Path
from urllib.parse import quote
from urllib.request import Request, urlopen


def read_json(path):
    return json.loads(path.read_text())


def request(base, token, path):
    req = Request(base + path, headers={"Authorization": "Bearer " + token})
    with urlopen(req, timeout=30) as response:
        return json.load(response)


def retained_host_grant(grant, published_reader):
    if grant["category"] != "host" or grant["scope"] != "device":
        raise ValueError("unexpected retained grant authority")
    # The prior-release reader exposes the host pattern directly.
    if published_reader and "subject" not in grant:
        pattern = grant.get("pattern")
    else:
        subject = grant.get("subject")
        if ("pattern" in grant or not isinstance(subject, dict)
                or subject.get("kind") != "destination_set"):
            raise ValueError("invalid retained host subject")
        targets = subject.get("targets")
        if not isinstance(targets, list) or len(targets) != 1:
            raise ValueError("expected one retained host destination")
        target = targets[0]
        if not isinstance(target, dict) or target.get("kind") != "destination":
            raise ValueError("invalid retained host destination")
        details = target.get("details")
        if (not isinstance(details, dict) or type(details.get("port")) is not int
                or details["port"] != 0):
            raise ValueError("expected retained host destination without port restriction")
        pattern = details.get("pattern")
    if not isinstance(pattern, str) or not pattern.strip():
        raise ValueError("missing retained host pattern")
    return {**{key: grant[key] for key in ("id", "scope", "category", "granted_at", "expires_at")},
            "pattern": pattern}


def retained_artifact(base, token, manifest):
    session_path = "/v1/sessions/" + manifest["session_id"]
    artifact_id = manifest["artifact_id"]
    req = Request(base + session_path + "/artifacts/" + artifact_id,
                  headers={"Authorization": "Bearer " + token})
    with urlopen(req, timeout=30) as response:
        return {"id": artifact_id, "mime": response.headers.get_content_type(),
                "sha256": hashlib.sha256(response.read()).hexdigest()}


def retained_facts(base, token, manifest, published_reader):
    grants = request(base, token, "/v1/approval-grants")["grants"]
    grant = next((item for item in grants if item["id"] == manifest["grant_id"]), None)
    if grant is None:
        raise ValueError("retained approval grant missing")
    return {"artifact": retained_artifact(base, token, manifest), "grant": retained_host_grant(grant, published_reader)}


def _open_pristine_store(fixture_dir, manifest):
    """Open the integrity-checked pristine fixture store.db in read-only mode."""
    store_path = Path(fixture_dir) / "store.db"
    if not store_path.is_file():
        raise ValueError("pristine fixture store.db missing")
    expected_digest = manifest.get("store_sha256")
    if not isinstance(expected_digest, str) or not expected_digest:
        raise ValueError("fixture manifest missing store_sha256")
    actual_digest = hashlib.sha256(store_path.read_bytes()).hexdigest()
    if actual_digest != expected_digest:
        raise ValueError("pristine fixture store.db integrity check failed")
    uri = f"file:{quote(str(store_path.resolve()))}?mode=ro&immutable=1"
    return sqlite3.connect(uri, uri=True)


def expected_chronological_message_ids(fixture_dir, manifest):
    """Read authoritative retained message ID order from the pristine fixture store.db."""
    conn = _open_pristine_store(fixture_dir, manifest)
    try:
        rows = conn.execute(
            "SELECT id FROM messages WHERE session_id = ? ORDER BY ord ASC, rowid ASC",
            (manifest["session_id"],),
        ).fetchall()
    finally:
        conn.close()
    ids = [row[0] for row in rows]
    if not ids:
        raise ValueError("pristine fixture store.db contains no messages for session")
    if len(ids) != len(set(ids)):
        raise ValueError("pristine fixture store.db contains duplicate message IDs")
    return ids


def expected_tool_result(fixture_dir, manifest):
    """Read authoritative retained tool_result payload from the pristine fixture store.db."""
    conn = _open_pristine_store(fixture_dir, manifest)
    try:
        cols = {row[1] for row in conn.execute("PRAGMA table_info(messages)").fetchall()}
        if "tool_result_json" not in cols:
            return None
        row = conn.execute(
            "SELECT tool_result_json FROM messages WHERE id = ? AND session_id = ?",
            (manifest["tool_result_message_id"], manifest["session_id"]),
        ).fetchone()
    finally:
        conn.close()
    if row is None or not row[0]:
        raise ValueError("pristine fixture store.db missing tool_result_json")
    data = json.loads(row[0])
    if not isinstance(data, dict) or not data.get("tool_call_id") or not data.get("content"):
        raise ValueError("pristine fixture tool_result_json is incomplete")
    return {key: data.get(key) for key in ("tool_call_id", "tool", "content", "outcome")}


def verify_retained_messages(observed_messages, expected_messages, expected_order):
    """Verify retained transcript content and relative chronological order, permitting new rows."""
    expected_by_id = {message["id"]: message for message in expected_messages}
    if len(expected_by_id) != len(expected_messages):
        raise ValueError("fixture semantic expectations contain duplicate message IDs")
    if set(expected_order) != set(expected_by_id) or len(expected_order) != len(expected_by_id):
        raise ValueError("pristine fixture message IDs do not match SEMANTICS.json")

    retained = []
    seen = set()
    duplicates = []
    for message in observed_messages:
        msg_id = message.get("id")
        if msg_id not in expected_by_id:
            continue
        if msg_id in seen:
            duplicates.append(msg_id)
        else:
            seen.add(msg_id)
        retained.append(message)

    missing = [msg_id for msg_id in expected_order if msg_id not in seen]
    if missing:
        raise ValueError("retained transcript missing message(s): " + ", ".join(missing))
    if duplicates:
        raise ValueError("retained transcript duplicated message(s): " + ", ".join(duplicates))

    for message in retained:
        if message != expected_by_id[message["id"]]:
            raise ValueError("retained transcript content changed: " + message["id"])

    observed_order = [message["id"] for message in retained]
    if observed_order != expected_order:
        raise ValueError(
            "retained transcript chronological order changed: "
            f"got {observed_order}, expected {expected_order}"
        )


def facts(base, token, manifest, published_reader):
    project = request(base, token, "/v1/projects/" + manifest["project_id"])
    if project["id"] != manifest["project_id"]:
        raise ValueError("seeded project missing")
    trust = request(base, token, "/v1/projects/" + project["id"] + "/trust")
    trust_read = {"unread_count": trust["unread_count"],
                  "surfaces": {surface["id"]: surface["seen"] for surface in trust["surfaces"]},
                  "review": trust["review"]}
    if (trust_read["unread_count"] != 0 or not all(trust_read["surfaces"].values())
            or not any(change["kind"] == "modified" and change["before"]
                       for change in trust_read["review"]["changes"])):
        raise ValueError("retained trust read baseline missing or changed")
    messages = []
    tool_result_observed = None
    path = "/v1/sessions/" + manifest["session_id"] + "/messages"
    response = request(base, token, path)
    for message in response["messages"]:
        messages.append({key: message.get(key) for key in ("id", "role", "content")})
        if message.get("id") == manifest["tool_result_message_id"] and message.get("role") == "tool":
            raw_tr = message.get("tool_result")
            if isinstance(raw_tr, dict):
                tool_result_observed = {
                    key: raw_tr.get(key) for key in ("tool_call_id", "tool", "content", "outcome")
                }
            elif message.get("content"):
                tool_result_observed = {"content": message.get("content")}
    if not any(item["id"] == manifest["tool_result_message_id"] and item["role"] == "tool" for item in messages):
        raise ValueError("tool_result missing")
    return {"project_id": project["id"], "trust_read": trust_read,
            "messages": messages,
            "tool_result": tool_result_observed,
            **retained_facts(base, token, manifest, published_reader)}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("capture", "verify", "verify-published"))
    parser.add_argument("--base", required=True)
    credentials = parser.add_mutually_exclusive_group(required=True)
    credentials.add_argument("--token-file", type=Path)
    credentials.add_argument("--token-stdin", action="store_true")
    parser.add_argument("--fixture", required=True, type=Path)
    parser.add_argument("--config-dir", required=True, type=Path)
    args = parser.parse_args()
    manifest = read_json(args.fixture / "MANIFEST.json")
    token = (sys.stdin.read(1024) if args.token_stdin else args.token_file.read_text()).strip()
    if not token:
        raise ValueError("semantic verifier credential is empty")
    observed = facts(args.base, token, manifest, args.mode == "verify-published")
    expected_path = args.fixture / "SEMANTICS.json"
    if args.mode == "capture":
        captured = {
            k: v for k, v in observed.items() if k != "tool_result"
        }
        captured["messages"] = sorted(observed["messages"], key=lambda item: item["id"])
        expected_path.write_text(json.dumps(captured, indent=2, sort_keys=True) + "\n")
        return
    preference_path = Path("app-state-v1/6465627567.json")
    if read_json(args.config_dir / preference_path) != read_json(args.fixture / preference_path):
        raise ValueError("retained application preference changed")
    subprocess.run(["node", str(Path(__file__).with_name("upgrade-editor-fixture.mjs")), "verify",
                    args.base, str(args.config_dir), str(args.fixture / "MANIFEST.json"), "--token-stdin"],
                   input=token, text=True, check=True)
    expected = read_json(expected_path)
    if observed["project_id"] != expected["project_id"]:
        raise ValueError("retained project identity changed")
    for key in ("artifact", "grant", "trust_read"):
        if observed[key] != expected[key]:
            raise ValueError("retained " + key + " changed")
    expected_order = expected_chronological_message_ids(args.fixture, manifest)
    verify_retained_messages(observed["messages"], expected["messages"], expected_order)
    want_tr = expected_tool_result(args.fixture, manifest)
    if want_tr is not None:
        if observed.get("tool_result") != want_tr:
            raise ValueError("retained tool_result changed or missing")
    expected_digest = manifest["semantics_sha256"]
    if hashlib.sha256(expected_path.read_bytes()).hexdigest() != expected_digest:
        raise ValueError("fixture semantic expectations changed")


if __name__ == "__main__":
    main()
