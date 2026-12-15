package portablepython_test

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWorkspaceSQLiteOrdinary(t *testing.T) {
	dir := t.TempDir()
	response, err := newRealPortablePythonService(t).ExecuteTool(t.Context(), portablepython.ToolRequest{
		RawArgs: map[string]any{"code": `
import sqlite3, os
assert "db" not in os.environ
assert all(name not in vars(sqlite3) for name in ("base64","json","math","os","re","unquote"))
class Ordinary(sqlite3.Connection):
    pass
db=sqlite3.connect(":memory:",factory=Ordinary)
assert isinstance(db,Ordinary)
with db:
    db.execute("CREATE TABLE t(v)")
    db.execute("INSERT INTO t VALUES(1)")
try:
    with db:
        db.execute("INSERT INTO t VALUES(2)")
        raise ValueError()
except ValueError:
    pass
db.row_factory=sqlite3.Row
row=db.execute("SELECT v FROM t").fetchone()
assert isinstance(row,sqlite3.Row) and row["V"]==1
assert db.execute("SELECT count(*) FROM t").fetchone()[0]==1
db.close()
def ordinary(name,*args,**kwargs):
    return name
for path in ("./$db/src.db", "other/@db/src.db","file:other/@db/src.db","plain.db","$dbase/src.db"):
    assert sqlite3.connect(path,factory=ordinary)==path
for path in ("file:$db/src.db", "file:/@db/src.db", "file://localhost/@db/src.db?mode=ro", "file:%24db%2Fsrc.db?cache=shared", "file:///%40db/src.db", "file://localhost/%40db_2/name.db", "$db/src.db", "@db/src.db"):
    try:
        sqlite3.connect(path,uri=True,factory=ordinary)
        raise AssertionError(path)
    except sqlite3.ProgrammingError:
        pass
os.environ["db"]="@db"
try:
    sqlite3.connect(os.path.expandvars("$db/src.db"))
    raise AssertionError("forged environment")
except sqlite3.DatabaseError:
    pass
`},
		ReadOnly: true, CallID: "ungranted", Actor: "coordinator", View: "primary", Surface: "agent", Roots: []pythondocuments.HostRootConfig{{ID: "visible", Dir: dir}},
	})
	testutil.FailErr(t, "run ungranted guest", err)
	files, err := os.ReadDir(dir)
	testutil.FailErr(t, "inspect ordinary files", err)
	if !response.CleanCompletion || response.ExitCode != 0 || response.Workspace.Requests != 0 || len(files) != 0 {
		t.Fatalf("guest exit=%d stderr=%q stop=%+v usage=%+v files=%v", response.ExitCode, response.Stderr, response.Stop, response.Workspace, files)
	}
}

func TestWorkspaceSQLiteCollision(t *testing.T) {
	resp := runAuthorizedGuest(t, t.TempDir(), `
from pathlib import Path
import os, sqlite3
assert "db" not in os.environ and os.environ["db_2"]=="@db_2"
basename="file %25%C3%A9.db"
for path in ("$db/"+basename,"@db/"+basename, "@db_2/file %é.db", "@db_2/"+basename+"-shm"):
    try:
        sqlite3.connect(path)
        raise AssertionError(path)
    except sqlite3.Error:
        pass
db=sqlite3.connect(Path(os.environ["db_2"])/basename)
idle=db.cursor()
cur=db.cursor()
for value in ("first","second"):
    assert cur.execute("select ?",(value,)).fetchone()==(value,)
for method in (lambda: db.executescript("SELECT 1"), lambda: db.serialize(), lambda: cur.executemany("SELECT 1",[])):
    try:
        method()
        raise AssertionError("unsupported")
    except sqlite3.NotSupportedError:
        pass
db.execute("CREATE TEMP TABLE tmp(v)")
db.execute("BEGIN")
db.execute("INSERT INTO tmp VALUES (1)")
db.rollback()
db.rollback()
assert db.execute("SELECT count(*) FROM tmp").fetchone()==(0,)
db.close()
db.close()
for handle in (cur,idle):
    for op in (handle.fetchone,lambda:handle.execute("SELECT 1")):
        try:
            op()
            raise AssertionError("closed cursor")
        except sqlite3.ProgrammingError:
            pass
    handle.close()
    handle.close()
`, &guestAuthority{namespace: "db_2", basename: "file %25%C3%A9.db"})
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Rows != 3 {
		t.Fatalf("guest exit=%d stderr=%q stop=%+v usage=%+v", resp.ExitCode, resp.Stderr, resp.Stop, resp.Workspace)
	}
}
