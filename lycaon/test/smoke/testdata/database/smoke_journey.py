"""Check live session database authority on the confined Linux smoke server."""
import shutil
from contextlib import closing, contextmanager
from hashlib import sha256
import re
import sqlite3
import json
import os
from pathlib import Path
from threading import Lock
import secrets
import signal
import subprocess
import sys
import time
from urllib.error import HTTPError, URLError
from uuid import uuid4

sys.path.insert(0, str(Path.cwd() / "scripts/coordinator-benchmark"))
from grounding.sidecar_runtime import SidecarSessionClient, probe_free_port
from scripted_provider import configure, local_endpoint, identities, reply
from journey_cases import DenFeed, create_file, editor_add, promoted_under_write, read_queue, recovered, save_queue


def operands(messages):
    values=set()
    for message in messages:
        if message.get("role") not in ("system","developer","user"):
            continue
        text=message.get("content")
        if isinstance(text,list):
            text="\n".join(part.get("text","") for part in text if part.get("type")=="text")
        if isinstance(text,str):
            values.update(re.findall(r"\$(?:db|scratch)(?:_[0-9]+)?/[a-zA-Z0-9_-]{1,64}\.db",text))
    return values


def require(condition, detail):
    if not condition:
        raise AssertionError(detail)


class Script:
    """Offer a predefined tool call only when it appears in this turn's schema."""
    def __init__(self):
        self.call = None
        self.content = None
        self.args = None
        self.tool = "command"
        self.lock = Lock()
        self.remaining = 0
        self.before_call = None

    def admit_exchange(self):
        with self.lock:
            if not self.remaining:
                return False
            self.remaining -= 1
            return True

    def __call__(self, raw):
        request = json.loads(raw)
        offered = [item["function"]["name"] for item in request.get("tools", [])]
        delta, reason = {"role": "assistant", "content": "Complete."}, "stop"
        if self.call is not None:
            call = self.call
            if call["function"]["name"] in offered:
                self.operands = operands(request["messages"])
                self.call = None
                if self.before_call is not None:
                    # Act while the turn is busy, before the call is delivered.
                    try:
                        self.before_call()
                    except Exception as exc:
                        self.failure = exc
                delta = {"role": "assistant", "tool_calls": [call]}
                reason = "tool_calls"
        else:
            replay = identities(request["messages"], self.id, self.tool, self.args)
            for msg in request["messages"]:
                if msg.get("role") == "tool" and msg.get("tool_call_id") in replay:
                    self.content = str(msg.get("content"))
        return reply(request, delta, reason)

    def command(self, client, session, command, evidence, *, tool="command", expected_status=0, exact_row=False,
                before_call=None, refusal=None):
        self.before_call = before_call
        self.failure = None
        self.args = dict(command=command) if tool == "command" else dict(code=command)
        self.tool = tool
        self.operands = set()
        self.id = "call_" + uuid4().hex
        self.content = None
        self.call = dict(id=self.id, index=0, type="function",
                         function=dict(name=tool, arguments=json.dumps(self.args)))
        # One request delivers the scripted call and one reports its result.
        # Bound retries per invocation, independent of journey length.
        with self.lock:
            require(self.remaining == 0, "previous exchange unfinished")
            self.remaining = 2
        submission = client.send_prompt(session, f"Run the requested analysis using the {tool} tool, then report.")
        # Completion belongs to this submission, never to a polling deadline.
        # The invoking harness owns cancellation and its deadlock guard.
        while True:
            state = client.request("/v1/sessions/" + session)
            require(state["status"] in ("idle", "preparing", "busy"), "session failed")
            with closing(sqlite3.connect(client.store.as_uri() + "?mode=ro", uri=True)) as db:
                terminal = db.execute("SELECT status,error_code FROM prompt_submissions WHERE session_id=? AND id=?",
                                      (session, submission["operation_id"])).fetchone()
            require(terminal and terminal[0] in ("complete", "queued", "running"), f"failed submission {terminal}")
            if terminal[0] == "complete" and state["status"] == "idle":
                break
            time.sleep(.15)
        with self.lock:
            require(self.remaining == 0, "missing provider exchange")
        if self.failure is not None:
            raise self.failure
        require(self.content is not None and state["status"] == "idle", f"undelivered call offered={self.call is None} status={state['status']}")
        with closing(sqlite3.connect(client.store.as_uri() + "?mode=ro", uri=True)) as db:
            terminal = db.execute("SELECT status FROM prompt_submissions WHERE session_id=? AND id=?",
                                  (session, submission["operation_id"])).fetchone()
            require(terminal == ("complete",), "submission did not complete")
            rows = db.execute("""SELECT m.tool_result_json FROM messages m
                       JOIN messages prompt ON prompt.id=? AND prompt.session_id=m.session_id
                       WHERE m.session_id=? AND m.role='tool' AND m.ord>prompt.ord
                       AND m.tool_result_call_id!='' ORDER BY m.ord""",
                              (submission["message_id"],session)).fetchall()
        require(len(rows) == 1, "ambiguous terminal result")
        result = json.loads(rows[0][0])
        receipt = result.get("command_program") or {}
        status = receipt.get("status_code")
        require(result.get("tool") == tool and result.get("tool_args") == self.args, "different tool result")
        if tool == "command":
            require(receipt.get("settled_at"), "unsettled receipt")
        else:
            execution = result.get("python_receipt_id")
            require(execution, "missing guest receipt")
            with closing(sqlite3.connect(client.store.as_uri() + "?mode=ro", uri=True)) as db:
                record = db.execute("""SELECT payload_json FROM python_receipts
                                       WHERE session_id=? AND execution_id=?""", (session, execution)).fetchone()
            require(record, "missing persisted guest receipt")
            guest = json.loads(record[0])
            delivery = json.loads(result["content"])
            require(guest["session_id"] == session and guest["execution_id"] == execution
                    and guest["clean_completion"] is True and not guest.get("stop"),
                    f"guest exit={guest['exit_code']} stop={bool(guest.get('stop'))} stderr={delivery.get('stderr', '')[-280:]!r}")
            status = guest["exit_code"]
            require(delivery["execution_id"] == execution and delivery["exit_code"] == status
                    and delivery["clean_completion"] is True and not delivery.get("stop")
                    and not delivery.get("stdout_truncated"), "missing clean guest result")
            require(delivery.get("stdout") == evidence + "\n",
                    f"unexpected guest stdout {delivery.get('stdout')!r}")
        if evidence is None:
            require(status != 0 and result.get("outcome") in {"error", "rejected"}, "missing refusal")
            # The settled refusal's code comes first in the host-stamped codes.
            require(refusal is None or (result.get("codes") or [None])[0] == refusal,
                    f"refusal codes={result.get('codes')} stop={receipt.get('stop_code')}")
        else:
            # A partial SQL query completes the tool invocation. Its process
            # status and diagnostics are what distinguish it from a true zero.
            require(status == expected_status and result.get("outcome") == "completed",
                    f"unexpected status={status} outcome={result.get('outcome')} settled={bool(receipt.get('settled_at'))}")
            if exact_row:
                # Host evidence tags precede the program, and policy feedback
                # may follow it. Bind the JSON body to this exact receipt.
                raw = result["content"]
                delivery, _ = json.JSONDecoder().raw_decode(raw, raw.index("{"))
                require(delivery["program_id"] == receipt["id"] and delivery["state"] == receipt["state"],
                        "unbound command body")
                require(delivery["status"] == status and delivery["stdout"] == evidence + "\n"
                        and not delivery.get("truncated"), f"unexpected row {delivery['stdout']!r}")
                if expected_status == 3:
                    require("incomplete_evidence=true" in delivery["stderr"]
                            and "truncated_output=false" in delivery["stderr"], "wrong reason for partial row")
            require(bool(re.search(r"(?:(?<![A-Za-z0-9_:])|\\n)" + re.escape(evidence) + r"(?![A-Za-z0-9_:])", self.content)),
                    "missing " + evidence)
        print("verified model delivery", evidence, status, flush=True)
        return submission["message_id"]


class ManagedSidecar:
    """Sidecar process directly owned and supervised by databasejourney.Run.

    The Go runner spawns the sidecar under Setpgid, captures its kernel
    incarnation before replying, and enforces cleanup on outer cancellation or
    script exit. EOF or a negative response is always treated as an error.
    """

    def __init__(self, req_fd, resp_file, sidecar_id, pid):
        self._req_fd = req_fd
        self._resp_file = resp_file
        self._id = sidecar_id
        self.pid = pid
        self.returncode = None
        self.crashed = False

    def _call(self, payload):
        return _control_call(self._req_fd, self._resp_file, payload)

    def poll(self):
        if self.returncode is not None:
            return self.returncode
        resp = self._call({"op": "status", "id": self._id})
        if resp.get("exited"):
            self.returncode = resp["exit_code"]
        return self.returncode

    def stop(self, *, timeout=25):
        resp = self._call({"op": "stop", "id": self._id, "signal": "TERM", "timeout_ms": int(timeout * 1000)})
        self.returncode = resp["exit_code"]
        if resp.get("timed_out"):
            raise subprocess.TimeoutExpired(cmd="sidecar", timeout=timeout)
        return self.returncode

    def crash(self):
        require(self.poll() is None, f"sidecar already exited ({self.returncode})")
        resp = self._call({"op": "stop", "id": self._id, "signal": "KILL"})
        self.returncode = resp["exit_code"]
        self.crashed = True
        return self.returncode


_CONTROL_RESP_FILES = {}


def _control_fds():
    req_fd = os.environ.get("PW_JOURNEY_CONTROL_REQ_FD")
    resp_fd = os.environ.get("PW_JOURNEY_CONTROL_RESP_FD")
    if not req_fd and not resp_fd:
        return None
    if not req_fd or not resp_fd:
        raise RuntimeError("incomplete sidecar control environment")
    req_num, resp_num = int(req_fd), int(resp_fd)
    resp_file = _CONTROL_RESP_FILES.get(resp_num)
    if resp_file is None:
        resp_file = os.fdopen(resp_num, "rb", buffering=0)
        _CONTROL_RESP_FILES[resp_num] = resp_file
    return req_num, resp_file


class ControlError(RuntimeError):
    """Structured failure on the Go-owned sidecar control channel."""

    def __init__(self, code, message):
        super().__init__(message)
        self.code = code


def _control_call(req_fd, resp_file, payload):
    raw = (json.dumps(payload, separators=(",", ":")) + "\n").encode()
    view = memoryview(raw)
    while view:
        written = os.write(req_fd, view)
        if written <= 0:
            raise ControlError("pipe_closed", "sidecar control request pipe closed")
        view = view[written:]
    line = resp_file.readline()
    if not line:
        raise ControlError("eof", f"sidecar control channel closed on {payload.get('op')}")
    resp = json.loads(line.decode())
    if not resp.get("ok"):
        raise ControlError(resp.get("code") or "rejected",
                           f"sidecar control {payload.get('op')} failed: {resp.get('error')}")
    return resp


def start_managed_sidecar(argv, *, cwd, env, log_path):
    """Ask databasejourney.Run to spawn and own a sidecar process group."""
    fds = _control_fds()
    if fds is None:
        raise RuntimeError("missing PW_JOURNEY_CONTROL_REQ_FD / PW_JOURNEY_CONTROL_RESP_FD")
    req_fd, resp_file = fds
    resp = _control_call(req_fd, resp_file, {
        "op": "start",
        "argv": [str(a) for a in argv],
        "cwd": str(cwd),
        "env": {str(k): str(v) for k, v in env.items()},
        "log_path": str(log_path),
    })
    return ManagedSidecar(req_fd, resp_file, resp["id"], resp["pid"])


class _StandaloneSidecar:
    """Process-group wrapper matching ManagedSidecar for standalone package journeys."""

    def __init__(self, proc):
        self._proc = proc
        self.pid = proc.pid
        self.crashed = False

    @property
    def returncode(self):
        return self._proc.returncode

    def poll(self):
        return self._proc.poll()

    def stop(self, timeout=25):
        if self._proc.poll() is None:
            try:
                os.killpg(self._proc.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
        try:
            return self._proc.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(self._proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            self._proc.wait()
            raise

    def crash(self):
        require(self._proc.poll() is None, f"sidecar already exited ({self._proc.returncode})")
        self.crashed = True
        try:
            os.killpg(self._proc.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        return self._proc.wait()


@contextmanager
def serve(root, executable, home, *, installed=False):
    home.mkdir(exist_ok=True)
    token = secrets.token_urlsafe(32)
    addr = "127.0.0.1:" + str(probe_free_port())
    env = {k: v for k, v in os.environ.items() if k.upper() in {
        "SYSTEMROOT", "WINDIR", "COMSPEC", "TEMP", "TMP", "TMPDIR", "PATHEXT"}}
    env.update(HOME=str(home), USERPROFILE=str(home), PATH=str(root), GOPROXY="off",
               LYCAON_COMMAND_PATH=str(root), LYCAON_API_TOKEN=token, LYCAON_ADDR=addr,
               LYCAON_ENGINE_ROOT=str((executable.parent if installed else root) / "engine-root"))
    if installed:
        env["LYCAON_CONFIG_ROOT"] = str(executable.parent)
    else:
        env.update(LYCAON_DEV="1", LYCAON_HARNESS="1", LYCAON_CONFIG_DIR=str(home / "config"),
                   LYCAON_DOCUMENT_CORE_BINARY=os.environ["LYCAON_DOCUMENT_CORE_BINARY"],
                   LYCAON_CONFIG_ROOT=str(Path.cwd() / "lycaon"))
    client = SidecarSessionClient("http://" + addr, token)
    client.store = home / "store.db"
    argv = [str(executable), "serve", "--db", str(home / "store.db")]
    cwd = executable.parent if installed else home
    log_path = home / "service.log"
    if _control_fds() is not None:
        proc = start_managed_sidecar(argv, cwd=cwd, env=env, log_path=log_path)
        client.process = proc
        try:
            while True:
                if proc.poll() is not None:
                    tail = log_path.read_bytes()[-2048:].lower()
                    causes = ("identity", "credential", "vault", "keyring", "keychain", "denied", "sandbox",
                              "schema", "catalog", "gitengine", "configuration", "policy", "not found")
                    hints = [reason for reason in causes if reason.encode() in tail]
                    raise AssertionError(f"sidecar exited at startup ({proc.returncode}, {hints})")
                try:
                    client.health()
                    break
                except URLError:
                    time.sleep(.1)
            print("serving", executable.name, flush=True)
            yield client
            if not proc.crashed:
                require(proc.stop(timeout=25) == 0, f"sidecar stopped with status {proc.returncode}")
        finally:
            if proc.poll() is None:
                proc.stop(timeout=25)
    else:
        with log_path.open("ab") as log:
            proc = _StandaloneSidecar(subprocess.Popen(argv, cwd=cwd, env=env, stdout=log, stderr=log,
                                                       start_new_session=True))
            client.process = proc
            try:
                while True:
                    if proc.poll() is not None:
                        tail = log_path.read_bytes()[-2048:].lower()
                        causes = ("identity", "credential", "vault", "keyring", "keychain", "denied", "sandbox",
                                  "schema", "catalog", "gitengine", "configuration", "policy", "not found")
                        hints = [reason for reason in causes if reason.encode() in tail]
                        raise AssertionError(f"sidecar exited at startup ({proc.returncode}, {hints})")
                    try:
                        client.health()
                        break
                    except URLError:
                        time.sleep(.1)
                print("serving", executable.name, flush=True)
                yield client
                if not proc.crashed:
                    require(proc.stop(timeout=25) == 0, f"sidecar stopped with status {proc.returncode}")
            finally:
                if proc.poll() is None:
                    proc.stop(timeout=25)


def failed_start(root, exe):
    """A sidecar that cannot start reports the same status as the program itself."""
    if _control_fds() is None:
        return
    argv = [str(exe), "serve", "--no-such-option"]
    env = {"HOME": str(root), "PATH": str(root)}
    direct = subprocess.run(argv, cwd=root, env=env, capture_output=True).returncode
    proc = start_managed_sidecar(argv, cwd=root, env=env, log_path=root / "failed-start.log")
    while proc.poll() is None:
        time.sleep(.05)
    require(direct != 0 and proc.returncode == direct, f"failed start reported {proc.returncode}, exited {direct}")


def images(home):
    return {p.relative_to(home): sha256(p.read_bytes()).hexdigest()
            for folder in home.rglob("session-databases") for p in folder.rglob("*") if p.is_file()}


def exercise(root, exe, *, installed=False, previous=None):
    failed_start(root, exe)
    home = root / "isolated"
    script = Script()
    script.id = None
    with local_endpoint(script) as (base, events):
        with serve(root, exe, home, installed=installed) as client:
            configure(client, base)
            project = client.request("/v1/projects", {"draft": True})
            require(project["is_draft"], "missing draft")
            root_id = project["roots"][0]["id"]
            session = client.request("/v1/sessions", dict(project_id=project["id"], posture="build", mode="ask"))["id"]
            client.wait_session_ready(session)
            script.command(client, session, """sqlite3 "$db/Draft.db" "SELECT 'zero='||count(*) FROM definitions;" """, "zero=0")
            require("$db/Draft.db" in script.operands, "missing draft context")
            script.command(client, session, """sqlite3 "$db/Draft.db" "CREATE TABLE denied(x);" """, None)
            if installed:
                script.command(client, session, """import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "Draft.db") as db:
    print("empty=" + str(db.execute("SELECT count(*) FROM definitions").fetchone()[0]))
    try:
        db.execute("CREATE TABLE forbidden(x)")
    except sqlite3.HostRefusalError as exc:
        if exc.host_code != "COMMAND_DATABASE_STOPPED":
            raise
    else:
        raise AssertionError("writable guest")
    if db.execute("SELECT count(*) FROM sqlite_master WHERE name='forbidden'").fetchone()[0] != 0:
        raise AssertionError("refused write changed database")
""", "empty=0", tool="python")
            require(not images(home), "fresh Ask initialized storage")
            session_url = "/v1/sessions/" + session
            client.request(session_url, {"mode": "agent"}, method="PATCH")
            url = "/v1/projects/" + project["id"]
            source = dict(path="origin.go", root_id=root_id)
            create_file(client, url, source)
            initial = "package example\nfunc Before() {}\n"
            def edit(before, after):
                client.request(url + "/source?checkout_target=project", dict(
                               **source, operation_id=str(uuid4()), encoding="utf-8", base_sha256=sha256(before.encode()).hexdigest(), content=after), method="PUT")
            edit("", initial)
            draft = Path(project["roots"][0]["path"])
            den = DenFeed(client, project["id"])
            initial = editor_add(script, client, den, session, url, root_id, draft / "origin.go", initial)
            script.command(client, session, """sqlite3 "$db/Draft.db" "CREATE TABLE notes(note TEXT); INSERT INTO notes VALUES('kept'); CREATE VIEW live AS SELECT name FROM definitions WHERE kind='function' AND name!='Added'; SELECT note||':'||name FROM notes, live;" """, "kept:Before")
            save_queue(script, client, session)
            conflict = root / "Collision"
            conflict.mkdir()
            guard = conflict / "owned.txt"
            guard.write_bytes(b"retained")
            saved = images(home)
            try:
                client.request(url + "/promotion", {"root_path": str(conflict)})
            except HTTPError as exc:
                require(json.loads(exc.read())["code"] == "folder_not_empty", "unexpected promotion failure")
            else:
                raise AssertionError("promoted into a nonempty destination")
            require(guard.read_bytes() == b"retained" and client.request(url)["is_draft"]
                    and images(home) == saved, "failed promotion changed source or notes")
            moved = root / "Promoted"
            moved.mkdir()
            promotion = promoted_under_write(script, client, den, session, url, root_id, moved, draft)
        with serve(root, exe, home, installed=installed) as client:
            recovered(script, client, session, url, root_id, moved, draft, promotion)
            edit(initial, initial.replace("Before", "After"))
        if previous is not None:
            saved_images = images(home)
            def storage():
                # A read-only SQLite open may create an empty WAL file.
                # Compare all bytes, treating absence as an empty log.
                database = (home / "store.db").read_bytes()
                wal = home / "store.db-wal"
                frames = wal.read_bytes() if wal.exists() else b""
                require(database, "missing session store")
                facts = len(database), sha256(database).hexdigest(), len(frames), sha256(frames).hexdigest()
                print("rollback store and WAL", facts, "wal_present", wal.exists(), flush=True)
                return facts
            store = storage()
            with serve(root, previous, home, installed=True) as client:
                health = client.health()
                require(health["status"] == "recovery" and health.get("recovery_reason") == "schema_mismatch"
                        and health["store_schema_version"] > health["schema_version"], "unexpected recovery status")
                # A prior release must refuse mutation against a newer store.
                try:
                    client.request("/v1/projects", {"draft": True})
                except HTTPError as exc:
                    require(exc.code == 503 and json.loads(exc.read())["code"] == "store_incompatible",
                            "unexpected rollback refusal")
                else:
                    raise AssertionError("old sidecar modified a newer store")
            require(store == storage(), "rollback rewrote the session store")
            require(saved_images and images(home) == saved_images, "rollback altered saved investigations")
            print("verified previous sidecar rollback", flush=True)
        with serve(root, exe, home, installed=installed) as client:
            fresh = client.request("/v1/sessions", dict(project_id=project["id"], posture="build", mode="ask"))["id"]
            client.wait_session_ready(fresh)
            # Started Agent chats cannot be downgraded. Use a new Ask chat for
            # implicit read-only and explicit read-only in the owning chat.
            persisted = images(home)
            script.command(client, fresh, """sqlite3 "$db/Promoted.db" "SELECT 'fresh='||name FROM definitions WHERE kind='function';" """, "fresh=After")
            script.command(client, fresh, """sqlite3 "$db/Promoted.db" "SELECT 'inherited='||count(*) FROM sqlite_schema WHERE name IN ('notes','live','review_queue');" """, "inherited=0")
            script.command(client, fresh, """sqlite3 "$db/Promoted.db" "CREATE TABLE forbidden(x);" """, None)
            require(images(home) == persisted, "fresh Ask changed existing images")
            require(persisted, "private storage absent")
            script.command(client, session, """sqlite3 -readonly "$db/Promoted.db" "SELECT note||':'||name FROM notes, live;" """, "kept:After")
            require(script.operands == {"$db/Promoted.db"}, f"next cue {sorted(script.operands)}")
            # Notes persist; the view follows the edit: Before retired, After unqueued.
            read_queue(script, client, session, "Promoted.db",
                       "Added:check-added:1,Before:check-before:0", "After")
            script.command(client, session, """sqlite3 "$db/Draft.db" "SELECT note FROM notes;" """, None)
            script.command(client, session, """sqlite3 -readonly "$db/Promoted.db" "INSERT INTO notes VALUES ('blocked');" """, None)
            if installed:
                script.command(client, session, r"""import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "Promoted.db") as db:
    db.execute("CREATE TEMP TABLE selected AS SELECT name FROM live")
    row = (None, -(2**63), 2**63-1, 1.25, "a\x00b", b"\xff")
    observed = db.execute("SELECT ?,?,?,?,?,?", row).fetchone()
    if observed != row or tuple(map(type, observed)) != tuple(map(type, row)):
        raise AssertionError("incorrect guest value or storage class")
    print("guest=" + ":".join(db.execute("SELECT note,name FROM notes,selected WHERE name=?", ("After",)).fetchone()))
""", "guest=kept:After", tool="python")
                from installed_guest import verify_live_guest
                verify_live_guest(script, client, session, moved)
            require(images(home) == persisted, "saved images changed under read-only operations")
            require((moved / "origin.go").read_text() == initial.replace("Before", "After"), "promoted text changed")
            require(not list(moved.rglob("*.db")), "private store leaked into promoted folder")
            peers(script, client, session, url, root)
        print("verified provider receipts", len(events))


def peers(script, client, session, url, root):
    location = root / "Peer"
    location.mkdir()
    (location / "origin.go").write_text("package peer\nfunc Distinct() {}\n")
    roots = url + "/roots"
    entry = dict(path=str(location), label="Peer")
    client.request(roots, entry)
    peer, = [r for r in client.request(url)["roots"] if r["label"] == "Peer"]
    query = ("ATTACH DATABASE '$db/Peer.db' AS peer; "
             "CREATE TABLE from_peer AS SELECT name FROM peer.definitions WHERE kind='function'; "
             "SELECT 'peer:'||name FROM from_peer")
    script.command(client, session, f'sqlite3 "$db/Promoted.db" "{query}"', "peer:Distinct")
    client.request(roots + "/" + peer["id"], method="DELETE")
    client.request(roots, entry)
    other, = [r for r in client.request(url)["roots"] if r["label"] == peer["label"]]
    require(other["id"] != peer["id"], "retargeted root")
    script.command(client, session, """sqlite3 "$db/Peer.db" "SELECT name FROM definitions;" """, None)
    require("$db/Peer.db" not in script.operands, "retargeted operand")
    script.command(client, session, """sqlite3 "$db/Promoted.db" "SELECT name FROM from_peer;" """, None)
    require("Distinct" not in script.content, "stale saved data disclosed")


def terminate(_signum, _frame):
    # Unwind the running sidecar context on CI shutdown.
    raise SystemExit("database qualification terminated")


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, terminate)
    exe = Path(sys.argv[1]).resolve(strict=True)
    root = Path(sys.argv[2]).resolve(strict=True)
    core = Path(os.environ["LYCAON_DOCUMENT_CORE_BINARY"]).resolve(strict=True)
    subprocess.run([str(exe), "diagnostics", "document-core"], check=True, cwd=root,
                   env={"HOME": str(root), "PATH": str(root), "LYCAON_DOCUMENT_CORE_BINARY": str(core)})
    payload = root / "engine-root"
    for directory in (Path.cwd() / "schemas", Path.cwd() / "lycaon-den/src-tauri/engine-root/gitengine"):
        shutil.copytree(directory, payload / directory.name)
    exercise(root, exe)
