package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestOneCommandCannotSaveWhatItReadFromATranscript(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	baseConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		tc.Host.RecordReaders = &recordrelations.Readers{
			Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
				return []recordrelations.MessagesRow{{MessageId: "m1", Role: "user", Body: "private words"}}, nil, nil
			},
		}
	}
	records, root := `"$db/`+workspace.RecordsName+`"`, `"$db/root.db"`
	read := `sqlite3 ` + records + ` 'SELECT body FROM messages'`
	save := func(table string) string {
		return `sqlite3 ` + root + ` "CREATE TABLE ` + table + `(x); INSERT INTO ` + table + ` VALUES ('private words')"`
	}

	got := callComposedProgram(t, f, read+`; `+save("copied"))
	if got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsCopyRefused.String() {
		t.Fatalf("save after a transcript read in one command: status=%d refusal=%+v, want COMMAND_RECORDS_COPY_REFUSED", got.Status, got.Refusal)
	}
	got = callComposedProgram(t, f, `sqlite3 `+records+` "SELECT 'CREATE TABLE piped AS SELECT ''' || body || ''';' FROM messages" | sqlite3 `+root)
	if got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsCopyRefused.String() {
		t.Fatalf("save of a piped transcript read: status=%d refusal=%+v, want COMMAND_RECORDS_COPY_REFUSED", got.Status, got.Refusal)
	}
	got = callComposedProgram(t, f, `sqlite3 `+root+` "CREATE TABLE late(x)"; `+read+` & wait $!; sqlite3 `+root+` "INSERT INTO late VALUES ('private words')"`)
	if got.Refusal == nil || got.Refusal.Code != policycode.CommandRecordsCopyRefused.String() {
		t.Fatalf("save after a background transcript read: status=%d refusal=%+v, want COMMAND_RECORDS_COPY_REFUSED", got.Status, got.Refusal)
	}
	for _, script := range []string{read, save("kept")} {
		if got := callComposedProgram(t, f, script); got.Status != 0 || got.Refusal != nil {
			t.Fatalf("%s: status=%d refusal=%+v, want success", script, got.Status, got.Refusal)
		}
	}
	list := callComposedProgram(t, f, `sqlite3 `+root+` "SELECT name FROM main.sqlite_schema WHERE name IN ('copied','piped','kept')"`)
	if list.Status != 0 || list.Stdout != "kept\n" {
		t.Fatalf("saved tables: status=%d stdout=%q refusal=%+v, want only kept", list.Status, list.Stdout, list.Refusal)
	}
	late := callComposedProgram(t, f, `sqlite3 `+root+` "SELECT count(*) FROM late"`)
	if late.Status != 0 || late.Stdout != "0\n" {
		t.Fatalf("rows saved after a background read: status=%d stdout=%q refusal=%+v, want none", late.Status, late.Stdout, late.Refusal)
	}
}

// A program that has a copy of protected records refused saves nothing, however
// it goes on: neither what it committed before nor what it still had open, in
// any database, nor its files. The same program without the copy saves it all.
func TestARefusedCopyLeavesNothingOfThePythonProgram(t *testing.T) {
	image, err := portablepython.DiscoverImageDir()
	if err != nil {
		bundledpython.Missing(t, false, err)
	}
	py, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open guest", err)
	defer func() { testutil.FailErr(t, "close guest", py.Close(t.Context())) }()

	const start = `import os, sqlite3
from pathlib import Path
dbs = Path(os.environ["db"])
root, peer = sqlite3.connect(dbs / "root.db"), sqlite3.connect(dbs / "peer.db")
Path("written.txt").write_text("from python")
root.execute("INSERT INTO notes VALUES ('committed')")
root.commit()
peer.execute("INSERT INTO notes VALUES ('open')")
`
	const refusedCopy = `
root.execute("ATTACH DATABASE ? AS records", (str(dbs / "records.db"),))
try:
    root.execute("INSERT INTO notes SELECT body FROM records.messages")
    raise AssertionError("the copy was accepted")
except sqlite3.DatabaseError as err:
    assert err.host_code == "COMMAND_RECORDS_COPY_REFUSED", repr(err)
`
	for _, c := range []struct {
		name, rest string
		saved      bool
	}{
		{"records read into a temporary table", `
peer.commit()
root.execute("ATTACH DATABASE ? AS records", (str(dbs / "records.db"),))
root.execute("CREATE TEMP TABLE seen AS SELECT body FROM records.messages")
`, true},
		{"program ends after the refusal", refusedCopy, false},
		{"program goes on to commit", refusedCopy + `
try:
    peer.commit()
    raise AssertionError("the open write was saved")
except sqlite3.DatabaseError as err:
    assert err.host_code == "COMMAND_RECORDS_COPY_REFUSED", repr(err)
`, false},
		{"program writes again", refusedCopy + `
peer.close()
again = sqlite3.connect(dbs / "peer.db")
try:
    again.execute("CREATE TABLE later(x)")
    raise AssertionError("a later write was accepted")
except sqlite3.DatabaseError as err:
    assert err.host_code == "COMMAND_RECORDS_COPY_REFUSED", repr(err)
Path("later.txt").write_text("from python")
`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, _, _, _ := recordsFixture(t, []string{"root", "peer"})
			profile := sandbox.ToolProfile{
				ID: "fixture", Tools: map[string]bool{"command": true, "python": true},
				CommandEffects: toolcontract.AllCommandEffects(), Records: []recordrelations.Kind{"session", "root"},
			}
			f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
			defer f.Boundary.SetProfileSource(nil)
			var stop *toolrejection.ToolReject
			configure := f.Configure
			f.Configure = func(tc *tools.ToolContext) {
				configure(tc)
				tc.Host.RecordReaders = &recordrelations.Readers{
					Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
						return []recordrelations.MessagesRow{{MessageId: "m1", Ord: 1, Role: "user", CreatedAt: "2026-01-01T00:00:00Z", Body: "protected", RowUntrusted: true}}, nil, nil
					},
				}
				tc.Effects.ReportTerminalStop = func(r *toolrejection.ToolReject) { stop = r }
			}
			for _, name := range []string{"root.db", "peer.db"} {
				if got := callComposedProgram(t, f, `sqlite3 "$db/`+name+`" 'CREATE TABLE notes(val TEXT)'`); got.Status != 0 {
					t.Fatalf("prepare %s: %+v", name, got)
				}
			}
			runner := &portablePythonRunner{boundary: f.Boundary, service: py}
			ctx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "command", "python").WithProgramTable(
				toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true, "write": true}})))
			raw, err := f.Invoke(t, ctx, "python", map[string]any{"code": start + c.rest}, runner.Run)
			testutil.FailErr(t, "run program", err)
			var out portablepython.ToolResponse
			testutil.FailErr(t, "decode response", json.Unmarshal([]byte(raw), &out))
			if out.ExitCode != 0 || out.CleanCompletion != c.saved {
				t.Fatalf("exit=%d clean=%t, want 0 and %t: %s", out.ExitCode, out.CleanCompletion, c.saved, raw)
			}
			if c.saved != (stop == nil) || stop != nil && (stop.Code != policycode.CommandRecordsCopyRefused || stop.Data["program_completed_effects"] != int64(0)) {
				t.Errorf("stop = %+v, want a refused copy without effects: %t", stop, !c.saved)
			}
			if stop != nil && !reflect.DeepEqual(stop.Data["records_read"], []string{"messages"}) {
				t.Errorf("records read = %v, want messages", stop.Data["records_read"])
			}
			for name, want := range map[string]string{"root.db": "committed\n", "peer.db": "open\n"} {
				if !c.saved {
					want = ""
				}
				got := callComposedProgram(t, f, `sqlite3 "$db/`+name+`" 'SELECT val FROM notes'`)
				if got.Status != 0 || got.Stdout != want {
					t.Errorf("%s holds %q, want %q: %+v", name, got.Stdout, want, got)
				}
			}
			for _, name := range []string{"written.txt", "later.txt"} {
				_, err := os.Stat(filepath.Join(f.Dir, name))
				if present := err == nil; present != (c.saved && name == "written.txt") {
					t.Errorf("%s in the project: %t (%v)", name, present, err)
				}
			}
		})
	}
}
