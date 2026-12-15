"""Verify the installed shell and guest report the same live call inventory."""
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
    # The missing callee stays absent throughout. Only the completeness of
    # the inspected source changes. An incomplete zero is never proof.
    query = "SELECT 'missing='||COUNT(*) FROM calls WHERE callee='AbsentForThisFixture'"

    def compare(partial):
        script.command(client, session, f'sqlite3 -readonly "$db/Promoted.db" "{query}"',
                       "missing=0", expected_status=3 if partial else 0)
        script.command(client, session, f'''import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "Promoted.db") as db:
    try:
        rows = db.execute({query!r}).fetchall()
    except sqlite3.PartialResultError:
        print("incomplete")
    else:
        if rows != [("missing=0",)]:
            raise AssertionError("incorrect negative result")
        print("complete")
''', "incomplete" if partial else "complete", tool="python")

    with standard_library(moved, "internal/abi/compiletype.go"):
        script.command(client, session, """sqlite3 -readonly "$db/Promoted.db" "SELECT caller FROM calls WHERE callee='CommonSize' ORDER BY line" """,
                       "RTypeSize")
        script.command(client, session, '''import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "Promoted.db") as db:
    got = db.execute("SELECT caller FROM calls WHERE callee=? ORDER BY line", ("CommonSize",)).fetchall()
    if got != [("RTypeSize",)]:
        raise AssertionError("incorrect call inventory")
    try:
        db.execute("SELECT FROM")
    except sqlite3.Error:
        pass
    else:
        raise AssertionError("invalid SQL accepted")
    print(got[0][0])
''', "RTypeSize", tool="python")
        compare(False)
        with standard_library(moved, "unicode/utf16/utf16.go"):
            compare(True)
        compare(False)
