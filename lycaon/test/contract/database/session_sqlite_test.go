package database

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestComposedSessionSQLite(t *testing.T) {
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	defer d.Close()
	area, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)
	var spawned atomic.Int32
	f.Configure = func(tc *tools.ToolContext) {
		tc.Host.Databases = area
		tc.Source.RecordViewProcess = func(int) error { spawned.Add(1); return nil }
	}
	for _, candidate := range []string{"empty", "unrelated"} {
		t.Run(candidate, func(t *testing.T) {
			path := ""
			if candidate == "unrelated" {
				path = t.TempDir()
				name := "sqlite3"
				if runtime.GOOS == "windows" {
					name += ".exe"
				}
				testutil.FailErr(t, "competing executable", os.WriteFile(filepath.Join(path, name), []byte("not a database client"), 0700))
			}
			t.Setenv("PATH", path)
			if _, err := exec.LookPath("sqlite3"); (err == nil) != (path != "") {
				t.Fatalf("ambiguous PATH control: %v", err)
			}
			got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" 'SELECT 8*7' | cat`)
			if got.Status != 0 || got.Stdout != "56\n" || got.NativeGaps != 0 || got.ExecutedChildren != 2 || spawned.Load() != 0 {
				t.Fatalf("dispatch %+v launches=%d", got, spawned.Load())
			}
			t.Logf("path=%s program=%s status=%d children=%d gaps=%d launches=%d", candidate, got.ProgramID, got.Status, got.ExecutedChildren, got.NativeGaps, spawned.Load())
		})
	}
	ordinary := filepath.Join(f.Dir, "root.db")
	db, err := sql.Open("sqlite", ordinary)
	testutil.FailErr(t, "open project database", err)
	_, err = db.ExecContext(ctx, "CREATE TABLE ordinary(marker TEXT); INSERT INTO ordinary VALUES ('external-731')")
	testutil.FailErr(t, "seed project database", err)
	testutil.FailErr(t, "close project database", db.Close())
	testutil.FailErr(t, "same-named project folder", os.Mkdir(filepath.Join(f.Dir, "@db"), 0o700))
	testutil.FailErr(t, "project notes", os.WriteFile(filepath.Join(f.Dir, "@db", "notes.txt"), []byte("project notes"), 0o600))
	original, err := os.ReadFile(ordinary)
	testutil.FailErr(t, "before image", err)
	for _, tc := range []struct{ script, want string }{
		{`ls "$db"`, "records.db\nroot.db\n"},
		{`ls "$db"/*.db`, filepath.FromSlash("/@db/records.db") + "\n" + filepath.FromSlash("/@db/root.db") + "\n"},
		{`stat -c '%s' "$db/root.db"`, "0\n"},
		{`cd "$db" && sqlite3 -readonly root.db 'select 19'`, "19\n"},
		{`sqlite3 -readonly @db/root.db 'select 31'`, "31\n"},
		{`sqlite3 -readonly "$db/root.db" "ATTACH '$db/records.db' AS r; SELECT 32"`, "32\n"},
		{`sqlite3 -readonly "$db/root.db" "ATTACH '@db/records.db' AS r; SELECT 33"`, "33\n"},
		{`cd "$db" && sqlite3 -readonly root.db "ATTACH 'records.db' AS r; SELECT 34"`, "34\n"},
		// A project folder that shares the reserved name keeps its own files.
		{`cat ./@db/notes.txt`, "project notes"},
		{`ls ./@db`, "notes.txt\n"},
		{`sqlite3 -readonly "$db/root.db" "select 41+1"`, "42\n"},
		{`printf 'select 11;\n' | sqlite3 -readonly "$db/root.db" | cat`, "11\n"},
		{`sqlite3 -readonly "$db"/ro*.db 'select 13'`, "13\n"},
		{`sqlite3 -readonly "$db/root.db" 'select 17' && sqlite3 -readonly @db/root.db 'select 18'`, "17\n18\n"},
		{`sqlite3 -readonly "$db/root.db" <<'SQL'
select 17;
SQL
`, "17\n"},
		{`printf '%s\n' "$(sqlite3 -readonly "$db/root.db" 'select 23')"`, "23\n"},
	} {
		raw, err := f.Call(t, ctx, tc.script)
		if err != nil {
			t.Fatalf("script %q: %v (%s)", tc.script, err, raw)
		}
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Status != 0 || outcome.Stdout != tc.want {
			t.Fatalf("%q: %+v", tc.script, outcome)
		}
	}
	for _, group := range []struct {
		code    string
		scripts []string
	}{
		{"COMMAND_DATABASE_NAME_UNKNOWN", []string{
			`sqlite3 -readonly "file:$db/root.db?mode=ro" 'select 5'`,
			`sqlite3 -readonly "file:%2F%40db%2Froot.db?mode=ro" 'select 5'`,
			`sqlite3 -readonly "file://localhost/@db/root.db" 'select 5'`,
			`sqlite3 -readonly "$db/records.db/" 'select 5'`,
			`sqlite3 -readonly "$db/root.db/" 'select 5'`,
			`sqlite3 -readonly "$db/../root.db" 'select 5'`,
			`sqlite3 -readonly "$db/root.db-wal" 'select 5'`,
			`sqlite3 -readonly "$db/root.db" "ATTACH './root.db' AS r"`,
			`sqlite3 -readonly "$db/root.db" "ATTACH 'file:$db/records.db' AS r"`,
			`sqlite3 -readonly "$db/root.db" "ATTACH './@db/records.db' AS r"`,
			`sqlite3 -readonly "` + filepath.Join(private, "bindings.sqlite") + `" '.tables'`,
			`sqlite3 -readonly "` + filepath.Join(filepath.Dir(private), "other", "private.db") + `" '.schema'`,
			`cat "$db/root.db-journal"`,
			`ln -s ./root.db "$db/symlink"`,
			`ln ./root.db "$db/hardlink"`,
			`mkdir "$db/unknown"`,
			`touch "$db/root.db-shm"`,
			`printf content > "$db/unknown.db"`,
		}},
		{"COMMAND_OPTION_UNSUPPORTED", []string{
			`sqlite3 --unknown "$db/root.db"`,
		}},
		{"COMMAND_DATABASE_OPERAND_PROTECTED", []string{
			`cat "$db/root.db"`,
			`printf fail > "$db/root.db"`,
			`sqlite3 -readonly "$db/root.db" 'select 3' >> "$db/root.db"`,
			`cp "$db/root.db" copied.db`,
			`cp ./root.db "$db/root.db"`,
			`mv "$db" renamed`,
			`mv ./root.db "$db/root.db"`,
			`ln -sr "$db/root.db" relative-link`,
			`rm "$db/root.db"`,
			`sed -i 's/a/b/g' "$db/root.db"`,
		}},
		{"COMMAND_NATIVE_FORM_UNSUPPORTED", []string{
			`ln ./root.db ./ordinary-hardlink`,
		}},
	} {
		for _, source := range group.scripts {
			raw, err := f.Call(t, ctx, source)
			programtest.RequirePathRefusal(t, source, raw, err, group.code)
			if spawned.Load() != 0 {
				t.Fatal("protected operand launched a process")
			}
			if seen := f.Executions(t)["command"]; seen != "" {
				t.Fatalf("protected path reached external dispatch %s %s", source, seen)
			}
		}
	}
	entries, err := os.ReadDir(private)
	if err != nil || len(entries) != 0 {
		t.Fatal("protected namespace changed", entries, err)
	}
	for _, name := range []string{"copied.db", "ordinary-hardlink", "relative-link"} {
		if _, err = os.Lstat(filepath.Join(f.Dir, name)); !os.IsNotExist(err) {
			t.Fatalf("refused operation published %s: %v", name, err)
		}
	}
	var launches int
	testutil.FailErr(t, "managed isolation", f.Database.QueryRowContext(ctx, `SELECT count(*) FROM invocation_program_executions WHERE operation_id='command' OR native_gap_json != ''`).Scan(&launches))
	if launches != 0 {
		t.Fatal("managed invocation reached a device gap", launches)
	}
	checkOrdinarySQLiteOwner(t, f, ordinary, original)
}

// Compare one actual project database with and without the virtual folder.
// The host process owner and file bytes must be identical on both paths.
func checkOrdinarySQLiteOwner(t *testing.T, f *databaseFixture, ordinary string, original []byte) {
	t.Helper()
	ctx := t.Context()
	var launches int
	before := f.Executions(t)["sqlite3"]
	const query = `sqlite3 -readonly ./root.db 'SELECT marker FROM ordinary'`
	invoke := func() (int, string, bool) {
		t.Helper()
		raw, err := f.Call(t, ctx, query)
		var result command.ProgramOutcome
		if err == nil {
			testutil.FailErr(t, "ordinary outcome", json.Unmarshal([]byte(raw), &result))
			if result.Status == 0 && result.Stdout != "external-731\n" {
				t.Fatalf("wrong SQLite result %+v", result)
			}
		}
		return result.Status, result.Stdout, err != nil
	}
	status, stdout, refused := invoke()
	f.Configure = nil
	baseStatus, baseOut, baseRefused := invoke()
	if status != baseStatus || stdout != baseOut || refused != baseRefused {
		t.Fatal("ordinary command deviated from unregistered control")
	}
	t.Logf("ordinary sqlite3 control status=%d refused=%v", status, refused)
	if executions := f.Executions(t); executions["sqlite3"] != before || executions["command"] == "" {
		t.Fatalf("ordinary path changed owner %v", executions)
	}
	testutil.FailErr(t, "ordinary receipt", f.Database.QueryRowContext(ctx, `SELECT count(*) FROM invocation_program_executions WHERE operation_id='command' AND native_command='external' AND native_gap_json=''`).Scan(&launches))
	if launches != 2 {
		t.Fatal("ordinary database did not retain the external tool owner", launches)
	}
	data, err := os.ReadFile(ordinary)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatal("ordinary database changed", err)
	}
	t.Logf("project=root.db owner=external executions=%d stdout=%q before=%x after=%x", launches, stdout, sha256.Sum256(original), sha256.Sum256(data))
}
