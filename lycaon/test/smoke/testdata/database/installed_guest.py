"""Verify the installed shell and guest report the same live call inventory."""
import secrets
import subprocess
from contextlib import contextmanager
from hashlib import sha256
from pathlib import Path


@contextmanager
def standard_library(root, name):
    # Use the same pinned sources as the native registry qualification.
    goroot = subprocess.check_output(["go", "env", "GOROOT"], cwd="lycaon", text=True).strip()
    data = (Path(goroot) / "src" / name).read_bytes()
    dest = root / Path(name).name
    with dest.open("xb") as stream:
        stream.write(data)
    try:
        print("source", name, sha256(data).hexdigest(), flush=True)
        yield
    finally:
        if dest.read_bytes() != data:
            raise AssertionError("analysis changed staged source")
        dest.unlink()


def verify_live_guest(script, client, session, moved):
    # A namesake in the project remains ordinary user data, even while
    # the managed path resolves a saved investigation in the same turn.
    ordinary = moved / "Promoted.db"
    marker = "ordinary=" + secrets.token_hex(6)
    with ordinary.open("x", encoding="utf-8") as stream:
        stream.write(marker + "\n")
    try:
        script.command(client, session, "cat ./Promoted.db", marker, exact_row=True)
        script.command(client, session, """sqlite3 -readonly "$db/Promoted.db" "SELECT note FROM notes" """,
                       "kept", exact_row=True)
        if ordinary.read_bytes() != (marker + "\n").encode():
            raise AssertionError("managed command touched the project namesake")
    finally:
        ordinary.unlink()

    # The missing callee stays absent throughout. Only the completeness of
    # the inspected source changes. An incomplete zero is never proof.
    missing = "COUNT(*) FROM calls WHERE callee='AbsentForThisFixture'"
    query = "SELECT 'missing='||" + missing

    def compare(partial):
        label = secrets.token_hex(6)
        native = f"SELECT '{label}|missing='||" + missing
        script.command(client, session, f'sqlite3 -readonly "$db/Promoted.db" "{native}"',
                       label + "|missing=0", expected_status=3 if partial else 0, exact_row=True)
        script.command(client, session, f'''import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "Promoted.db") as db:
    try:
        rows = db.execute({query!r}).fetchall()
    except sqlite3.PartialResultError:
        print("{label}" + "|partial")
    else:
        if rows != [("missing=0",)]:
            raise AssertionError("incorrect negative result")
        print("{label}" + "|complete|" + rows[0][0])
''', label + ("|partial" if partial else "|complete|missing=0"), tool="python")

    with standard_library(moved, "internal/abi/compiletype.go"):
        script.command(client, session, """sqlite3 -readonly "$db/Promoted.db" "SELECT caller FROM calls WHERE callee='CommonSize' ORDER BY line" """,
                       "RTypeSize", exact_row=True)
        script.command(client, session, '''import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "Promoted.db") as db:
    got = db.execute("SELECT caller FROM calls WHERE callee=? ORDER BY line", ("CommonSize",)).fetchall()
    if got != [("RTypeSize",)]:
        raise AssertionError("incorrect call inventory")
    try:
        db.execute("SELECT (")
    except sqlite3.DatabaseError as exc:
        if not isinstance(exc, sqlite3.DatabaseError) or getattr(exc, "host_code", "") != "COMMAND_DATABASE_STOPPED":
            raise
    else:
        raise AssertionError("invalid SQL accepted")
    print(got[0][0])
''', "RTypeSize", tool="python")
        compare(False)
        with standard_library(moved, "unicode/utf16/utf16.go"):
            compare(True)
        compare(False)
    script.command(client, session, """sqlite3 -readonly "$db/Promoted.db" "SELECT 'stale='||COUNT(*) FROM files WHERE path IN ('compiletype.go','utf16.go')" """,
                   "stale=0", exact_row=True)
