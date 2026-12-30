"""Lifecycle cases the database journey runs against the real sidecar.

Each case compares independent observations (HTTP responses, the event
stream Den consumes, model deliveries and disk) with an explicit sequence.
"""
import json
import os
import signal
import stat
import time
import urllib.request
from contextlib import contextmanager
from hashlib import sha256
from pathlib import Path
from threading import Lock, Thread
from uuid import uuid4

EDITOR = "journey-editor"


def require(condition, detail):
    if not condition:
        raise AssertionError(detail)


class DenFeed:
    """Record the project and editor topics of the stream Den subscribes to."""

    def __init__(self, client, project_id):
        query = f"?project_id={project_id}&client_id={EDITOR}"
        request = urllib.request.Request(client.base_url + "/v1/events" + query,
                                         headers={"Authorization": "Bearer " + client.token,
                                                  "Accept": "text/event-stream"})
        self.stream = urllib.request.urlopen(request)
        self.project_id = project_id
        self.lock = Lock()
        self.events = []
        self.end = None
        self.thread = Thread(target=self.read, daemon=True)
        self.thread.start()

    def read(self):
        end = "the host closed the stream"
        try:
            for raw in self.stream:
                if not raw.startswith(b"data:"):
                    continue
                envelope = json.loads(raw[5:])
                if envelope.get("topic") not in ("project", "editor_document"):
                    continue
                with self.lock:
                    self.events.append(envelope)
        except Exception as error:  # Whatever stops the reader ends every wait on it.
            end = repr(error)
        finally:
            with self.lock:
                self.end = end

    def ended(self):
        """Why no further event can arrive, or None while the stream is open."""
        with self.lock:
            return self.end

    def projects(self):
        """Distinct consecutive promotion states Den would render."""
        states = []
        with self.lock:
            events = list(self.events)
        for envelope in events:
            if envelope["topic"] != "project":
                continue
            project = envelope["data"].get("project")
            if not project or project["id"] != self.project_id:
                continue
            promotion = project.get("promotion")
            state = (project["is_draft"], promotion and promotion["phase"], promotion and promotion.get("recovery_code"),
                     tuple((r["id"], r["label"]) for r in project["roots"]))
            if not states or states[-1] != state:
                states.append(state)
        return states

    def documents(self, document_id):
        """Distinct consecutive (revision, dirty, base) states of one document."""
        states = []
        with self.lock:
            for e in self.events:
                if e["topic"] == "editor_document" and e["data"]["id"] == document_id:
                    state = (e["data"]["revision"], e["data"]["dirty"], e["data"]["base_sha256"])
                    if not states or states[-1] != state:
                        states.append(state)
        return states

    def close(self):
        self.stream.close()


def await_state(observe, ready, detail, ended=lambda: None):
    """Poll an observation until the host settles. The harness owns the deadline.

    ended tells why the observation can no longer change. It is read first, so
    an event that arrived before the end still counts.
    """
    while True:
        end = ended()
        value = observe()
        if ready(value):
            return value
        require(end is None, f"{detail} never arrived, {end}: {value}")
        time.sleep(.1)


def create_file(client, url, source):
    """Create an empty file. The host can answer before the create has ended."""
    operation = str(uuid4())
    answer = client.request(url + "/source?checkout_target=project", dict(**source, kind="file", operation_id=operation))
    if answer.get("operation_id") != operation:
        return
    ended = answer if answer["complete"] else await_state(
        lambda: client.request(f"{url}/source/operations/{operation}"), lambda state: state["complete"], "file creation")
    require(ended["state"] == "completed", f"file creation ended as {ended}")


def functions(script, client, session, operand, label, expected):
    """One model-visible observation of the live function set, in name order."""
    query = f"SELECT '{label}='||group_concat(name, ',') FROM (SELECT name FROM definitions WHERE kind='function' ORDER BY name)"
    script.command(client, session, f'sqlite3 -readonly "$db/{operand}" "{query}"',
                   f"{label}=" + ",".join(expected), exact_row=True)


def editor_add(script, client, den, session, url, root_id, path, before):
    """Add a function through the editor document owner: draft, then save."""
    after = before + "func Added() {}\n"
    documents = url + "/editor-documents"
    document = client.request(documents + "?checkout_target=project", dict(root_id=root_id, path=path.name, client_id=EDITOR))
    require(not document["dirty"] and document["base_sha256"] == sha256(before.encode()).hexdigest(),
            "editor opened a different base")
    drafted = client.request(f"{documents}/{document['id']}", dict(
        client_id=EDITOR, operation_id=str(uuid4()), expected_revision=document["revision"], content=after,
        eol="lf", mixed_eol=False, history_vector=None, session_id=session), method="PUT")
    require(drafted["dirty"] and drafted["revision"] == document["revision"] + 1
            and path.read_text() == before, "unsaved draft reached disk")
    # Live tables admit the current editor overlay before it is saved.
    functions(script, client, session, "Draft.db", "drafted", ["Added", "Before"])
    saved = client.request(f"{documents}/{document['id']}/save", dict(
        client_id=EDITOR, expected_revision=drafted["revision"], operation_id=str(uuid4()), session_id=session))
    require(not saved["dirty"] and path.read_text() == after
            and saved["base_sha256"] == sha256(after.encode()).hexdigest(), "editor save not published")
    functions(script, client, session, "Draft.db", "saved", ["Added", "Before"])
    seen = den.documents(document["id"])
    require(seen == [(document["revision"], False, document["base_sha256"]),
                     (drafted["revision"], True, document["base_sha256"]),
                     (saved["revision"], False, saved["base_sha256"])], f"editor events {seen}")
    client.request(f"{documents}/{document['id']}/leave", dict(client_id=EDITOR))
    return after


QUEUE = ("SELECT 'queue='||group_concat(item, ',') FROM (SELECT q.name||':'||q.note||':'||"
         "EXISTS(SELECT 1 FROM definitions d WHERE d.kind='function' AND d.name=q.name) AS item "
         "FROM review_queue q ORDER BY q.name); "
         "SELECT 'unqueued='||ifnull(group_concat(name, ','), '') FROM (SELECT name FROM queue_view WHERE queued=0 ORDER BY name)")


def save_queue(script, client, session):
    """A saved review queue with notes, and a view over live definitions."""
    script.command(client, session, '''sqlite3 "$db/Draft.db" "CREATE TABLE review_queue(name TEXT PRIMARY KEY, note TEXT NOT NULL); '''
                   '''INSERT INTO review_queue SELECT name, 'check-'||lower(name) FROM definitions WHERE kind='function'; '''
                   '''CREATE VIEW queue_view AS SELECT d.name AS name, q.name IS NOT NULL AS queued FROM definitions d '''
                   '''LEFT JOIN review_queue q ON q.name=d.name WHERE d.kind='function'; '''
                   '''SELECT 'queued='||count(*) FROM review_queue;"''', "queued=2")
    read_queue(script, client, session, "Draft.db", "Added:check-added:1,Before:check-before:1", "")


def read_queue(script, client, session, operand, queue, unqueued):
    script.command(client, session, f'sqlite3 -readonly "$db/{operand}" "{QUEUE}"',
                   f"queue={queue}\nunqueued={unqueued}", exact_row=True)


def promoted_under_write(script, client, den, session, url, root_id, moved, draft):
    """Queue a promotion while a write turn is in flight, then crash after its registry commit.

    The queued promotion stops the in-flight write with a typed refusal, so the
    saved queue must be unchanged after recovery.

    The drafts folder is made read-only first, so cleanup after the commit
    cannot finish. The state left on disk and in the registry is the state a
    crash during cleanup leaves behind.
    """
    drafts = draft.parent
    mode = stat.S_IMODE(drafts.stat().st_mode)
    queued = {}

    def promote():
        # The turn is busy: the host keeps the durable intent and defers it.
        queued.update(client.request(url + "/promotion", {"root_path": str(moved)}))

    drafts.chmod(0o500)
    try:
        write = """sqlite3 "$db/Draft.db" "INSERT INTO review_queue VALUES('Concurrent', 'check-concurrent'); SELECT 'written='||changes();" """
        script.command(client, session, write, None, before_call=promote, refusal="COMMAND_DATABASE_STOPPED")
        require(queued["is_draft"] and queued["promotion"]["phase"] == "queued"
                and "recovery_code" not in queued["promotion"], f"promotion was not deferred {queued.get('promotion')}")
        committed = await_state(lambda: client.request(url),
                                lambda p: p["promotion"] and p["promotion"]["phase"] == "committed" and "recovery_code" in p["promotion"],
                                "promotion commit")
        require(not committed["is_draft"] and [(r["id"], r["label"]) for r in committed["roots"]] == [(root_id, "Promoted")],
                "committed roots")
        require(draft.is_dir() and (moved / "origin.go").is_file(), "commit left no installed folder")
        draft_root, promoted_root = ((root_id, "Draft"),), ((root_id, "Promoted"),)
        rendered = await_state(den.projects, lambda states: any(state[2] for state in states), "Den promotion states", den.ended)
        require(rendered == [(True, "queued", None, draft_root), (True, "staged", None, draft_root),
                                   (True, "installed", None, draft_root), (False, "committed", None, promoted_root),
                                   (False, "committed", "cleanup_failed", promoted_root)], f"Den promotion states {rendered}")
        crash(client)
    finally:
        drafts.chmod(mode)
    return committed["promotion"]


def recovered(script, client, session, url, root_id, moved, draft, promotion):
    """After restart the host finishes the committed promotion exactly once."""
    project = client.request(url)
    require(project["promotion"] is None and not project["is_draft"]
            and [(r["id"], r["label"], r["path"]) for r in project["roots"]] == [(root_id, "Promoted", str(moved))],
            f"recovery left {project.get('promotion')}")
    reservation = Path(promotion["destination_path"] + ".paintedwolf-promote-" + project["id"] + ".reservation")
    stage = reservation.with_name(reservation.name.replace(".reservation", ".stage"))
    require(not draft.exists() and not reservation.exists() and not stage.exists(), "promotion work area retained")
    read_queue(script, client, session, "Promoted.db", "Added:check-added:1,Before:check-before:1", "")
    require(script.operands == {"$db/Promoted.db"}, f"next cue {sorted(script.operands)}")


def crash(client):
    """SIGKILL the sidecar and its private process group without shutdown.

    Under databasejourney.Run the sidecar is owned by Go via ManagedSidecar
    (incarnation-checked SignalGroup). Standalone callers fall back to killpg
    before proc.wait() while proc is still an unwaited child.
    """
    proc = client.process
    if hasattr(proc, "crash"):
        status = proc.crash()
        require(status == -signal.SIGKILL, f"crashed sidecar reported status {status}")
        print("crashed sidecar", proc.pid, flush=True)
        return
    require(proc.poll() is None, f"sidecar already exited ({proc.returncode})")
    try:
        os.killpg(proc.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    proc.wait()
    print("crashed sidecar", proc.pid, flush=True)
