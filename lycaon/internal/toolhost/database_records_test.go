package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// The records entry is in every frame, whatever roots it holds. It resolves
// by mount identity, keeps only TEMP objects and never touches session storage.
func TestRecordsEntryInEveryFrame(t *testing.T) {
	relation, key := keyedSourceRelation(t)
	records := `"$db/` + workspace.RecordsName + `"`
	for _, session := range []struct {
		name   string
		labels []string
	}{
		{"no root", nil},
		{"one root", []string{"root"}},
		{"root labeled like the entry", []string{strings.TrimSuffix(workspace.RecordsName, ".db")}},
		{"root labeled like the entry in another case", []string{strings.ToUpper(strings.TrimSuffix(workspace.RecordsName, ".db"))}},
		{"root labeled with .db suffix", []string{workspace.RecordsName}},
		{"root labeled in preview namespace", []string{"preview-1"}},
	} {
		t.Run(session.name, func(t *testing.T) {
			f, private, frame, launches := recordsFixture(t, session.labels)
			names := []string{workspace.RecordsName}
			for _, e := range frame.Entries() {
				if workspace.ReservedOperand(e.Name) {
					t.Fatalf("root %q took reserved operand %q", e.Label, e.Name)
				}
				names = append(names, e.Name)
			}
			slices.Sort(names)
			entry, err := frame.Lookup(workspace.RecordsName)
			if err != nil || !entry.Records() || entry.RootID() != "" {
				t.Fatalf("records lookup %+v %v", entry, err)
			}
			for _, probe := range []struct{ script, want string }{
				{`ls "$db"`, strings.Join(names, "\n") + "\n"},
				{`stat -c '%s' ` + records, "0\n"},
				{`sqlite3 ` + records + ` 'CREATE TEMP TABLE t(x); INSERT INTO t VALUES(7); SELECT x FROM t'`, "7\n"},
				{`cd "$db" && sqlite3 ` + workspace.RecordsName + ` 'SELECT 19'`, "19\n"},
				{`mkdir -p nested/sub && cd nested/sub && sqlite3 "$db/` + workspace.RecordsName + `" 'SELECT 23'`, "23\n"},
			} {
				got := callComposedProgram(t, f, probe.script)
				if got.Status != 0 || got.Stdout != probe.want {
					t.Fatalf("%s: %+v", probe.script, got)
				}
			}
			for _, script := range []string{
				`sqlite3 ` + records + ` 'CREATE TABLE kept(x)'`,
				`sqlite3 ` + records + ` 'CREATE VIEW kept AS SELECT 1'`,
				`sqlite3 ` + records + ` 'SELECT 1 FROM ` + relation + ` WHERE 0'`,
			} {
				if got := callComposedProgram(t, f, script); got.Status == 0 || got.CompletedEffects != 0 {
					t.Fatalf("records entry accepted %s: %+v", script, got)
				}
			}
			for _, e := range frame.Entries() {
				root := `"$db/` + e.Name + `"`
				direct := callComposedProgram(t, f, `sqlite3 -readonly `+root+` 'SELECT count(*) FROM `+relation+`'`)
				for _, script := range []string{
					`sqlite3 -readonly ` + root + ` "ATTACH '$db/` + workspace.RecordsName + `' AS records; SELECT count(*) FROM ` + relation + `"`,
					`sqlite3 ` + records + ` "ATTACH '$db/` + e.Name + `' AS peer; SELECT count(*) FROM peer.` + relation + `"`,
					`sqlite3 ` + records + ` "ATTACH '$db/` + e.Name + `' AS peer; CREATE TEMP TABLE seen AS SELECT ` + key + ` FROM peer.` + relation + `; SELECT count(*) FROM seen JOIN peer.` + relation + ` r ON r.` + key + ` = seen.` + key + `"`,
				} {
					got := callComposedProgram(t, f, script)
					if direct.Status != 0 || got.Status != 0 || got.Stdout != direct.Stdout {
						t.Fatalf("%s: %+v, direct %+v", script, got, direct)
					}
				}
			}
			requireRecordsRefusals(t, f, launches)
			if entries, err := os.ReadDir(private); err != nil || len(entries) != 0 {
				t.Fatal("records entry touched session storage", entries, err)
			}
		})
	}
}

// The records entry is one of the four additional attachments, in either
// direction.
func TestRecordsEntryCountsTowardAttachments(t *testing.T) {
	f, _, frame, _ := recordsFixture(t, []string{"a", "b", "c", "d", "e"})
	var roots []string
	for _, e := range frame.Entries() {
		roots = append(roots, e.Name)
	}
	attach := func(names ...string) string {
		var b strings.Builder
		for i, name := range names {
			b.WriteString("ATTACH '$db/" + name + "' AS p" + string(rune('a'+i)) + "; ")
		}
		return b.String()
	}
	for _, main := range []string{roots[0], workspace.RecordsName} {
		peers := []string{workspace.RecordsName, roots[1], roots[2], roots[3], roots[4]}
		if main == workspace.RecordsName {
			peers = roots[:5]
		}
		base := `sqlite3 -readonly "$db/` + main + `" "`
		if got := callComposedProgram(t, f, base+attach(peers[:4]...)+`SELECT 4"`); got.Status != 0 || got.Stdout != "4\n" {
			t.Fatalf("four attachments from %s: %+v", main, got)
		}
		if got := callComposedProgram(t, f, base+attach(peers...)+`SELECT 5"`); got.Status == 0 || got.Stdout != "" {
			t.Fatalf("fifth attachment from %s: %+v", main, got)
		}
	}
}

func recordsFixture(t *testing.T, labels []string) (*programtest.Fixture, string, *workspace.Frame, *atomic.Int32) {
	t.Helper()
	f := newComposedProgramFixture(t)
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}}}
	var sources []projectroot.RootRef
	for i, label := range labels {
		id := "r" + string(rune('1'+i))
		dir := f.Dir
		if i > 0 {
			dir = filepath.Join(f.Dir, label)
			testutil.FailErr(t, "root directory", os.Mkdir(dir, 0700))
		}
		testutil.FailErr(t, "root source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() { helper() }\n\nfunc helper() {}\n"), 0600))
		reg.Roots = append(reg.Roots, workspace.Root{ID: id, Label: label, Variable: label, Authority: id, Visible: true})
		sources = append(sources, projectroot.RootRef{ID: id, Label: label, Path: dir, IsPrimary: i == 0})
	}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "private directory", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(t.Context(), reg, reg.Scope)
	testutil.FailErr(t, "capture", err)
	var launches atomic.Int32
	f.Configure = func(tc *tools.ToolContext) {
		tc.Host.Databases = frame
		if len(sources) > 0 {
			tc.Source.Roots = sources
		}
		tc.Source.RecordViewProcess = func(int) error { launches.Add(1); return nil }
	}
	return f, private, frame, &launches
}

// keyedSourceRelation picks a source relation with a single-column key, so a
// join on that key matches each row exactly once.
func keyedSourceRelation(t *testing.T) (string, string) {
	t.Helper()
	objects, err := schema.Objects()
	testutil.FailErr(t, "schema objects", err)
	for _, o := range objects {
		var keys []string
		for _, c := range o.Columns {
			if c.Key > 0 {
				keys = append(keys, c.Name)
			}
		}
		if o.Kind == schema.Graph && len(keys) == 1 {
			return o.Name, keys[0]
		}
	}
	t.Fatal("schema declares no keyed source relation")
	return "", ""
}

// The entry has the file semantics of a root entry: no raw access, no
// alternate spelling and never a device sqlite3.
func requireRecordsRefusals(t *testing.T, f *programtest.Fixture, launches *atomic.Int32) {
	t.Helper()
	name := workspace.RecordsName
	for _, group := range []struct {
		code    string
		scripts []string
	}{
		{"COMMAND_DATABASE_STOPPED", []string{
			`sqlite3 -readonly "file:$db/` + name + `?mode=ro" 'select 5'`,
			`sqlite3 -readonly "$db/../` + name + `" 'select 5'`,
			`sqlite3 -readonly "$db/./` + name + `" 'select 5'`,
			`sqlite3 -readonly "$db/` + name + `-journal" 'select 5'`,
		}},
		{"COMMAND_OPERAND_INVALID", []string{
			`cat "$db/` + name + `"`,
			`printf fail > "$db/` + name + `"`,
			`sqlite3 -readonly "$db/` + name + `" 'select 3' >> "$db/` + name + `"`,
			`cp "$db/` + name + `" copied.db`,
			`mv "$db/` + name + `" moved.db`,
			`rm "$db/` + name + `"`,
			`ln -sr "$db/` + name + `" relative-link`,
		}},
		// A root entry gives the same codes for both link forms.
		{"SURVEY_PATH_ESCAPE", []string{
			`ln -s "$db/` + name + `" linked.db`,
		}},
	} {
		for _, script := range group.scripts {
			raw, err := f.Call(t, t.Context(), script)
			testutil.FailErr(t, script, err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode "+script, json.Unmarshal([]byte(raw), &out))
			if out.StopCode != group.code || out.Status == 0 || out.Stdout != "" || out.CompletedEffects != 0 || out.UncertainEffects != 0 {
				t.Fatalf("%s: want %s, got %+v", script, group.code, out)
			}
			if seen := f.Executions(t)["command"]; seen != "" || launches.Load() != 0 {
				t.Fatalf("%s reached external dispatch %q launches=%d", script, seen, launches.Load())
			}
		}
	}
}

// The read-only records mount coexists with writable roots across command,
// Python database bindings, narrowing, no-root frames, and recovery without
// widening writable authority.
func TestRecordsEntrySideBySideCommandPythonAndRecovery(t *testing.T) {
	f, private, frame, _ := recordsFixture(t, []string{"root", "peer"})
	records := `"$db/` + workspace.RecordsName + `"`

	// Command route: read-only records mount works beside a root and refuses persistent DDL.
	if got := callComposedProgram(t, f, `ls "$db"`); got.Status != 0 || !strings.Contains(got.Stdout, workspace.RecordsName) || !strings.Contains(got.Stdout, "root.db") {
		t.Fatalf("command ls: %+v", got)
	}
	if got := callComposedProgram(t, f, `sqlite3 `+records+` 'CREATE TABLE forbidden(x)'`); got.Status == 0 || got.CompletedEffects != 0 {
		t.Fatalf("records entry accepted persistent DDL: %+v", got)
	}

	// Python route bindings: records.db is admitted alongside matched roots,
	// survives narrowing, survives no-root frames, and stays read-only even when
	// opened with readonly=false.
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "command effects", err)
	profile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: effects}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	defer f.Boundary.SetProfileSource(nil)
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	ctx := toolreach.WithRequest(t.Context(), toolreach.Freeze(offered, plan).WithProgramTable(programs))

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, Agent: "fixture"},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: t.TempDir()},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{
			{ID: "r1", Label: "root", Path: f.Dir, IsPrimary: true},
			{ID: "r2", Label: "peer", Path: filepath.Join(f.Dir, "peer")},
		}},
	}
	allRoots := []pythondocuments.HostRootConfig{
		{ID: "r1", Dir: f.Dir},
		{ID: "r2", Dir: filepath.Join(f.Dir, "peer")},
	}
	provider := pythonDatabases(ctx, f.Boundary, tc, allRoots, "python", false)
	if provider == nil {
		t.Fatal("pythonDatabases returned nil for two-root + records frame")
	}
	dbs, err := provider(ctx, "exec-all")
	testutil.FailErr(t, "open python databases (all roots)", err)
	if !slices.Equal(dbs.Order, []string{"root.db", "peer.db", workspace.RecordsName}) {
		t.Fatalf("all-roots order = %v, want [root.db peer.db records.db]", dbs.Order)
	}
	if dbs.Writable[workspace.RecordsName] {
		t.Fatal("records.db must never be marked writable in python bindings")
	}
	// Attempting to open records.db with readonly=false must still yield a read-only memory lease.
	recLease, err := dbs.Broker.Open(ctx, dbs.Roots[workspace.RecordsName], false)
	testutil.FailErr(t, "open records lease via python broker", err)
	if !recLease.Records || !recLease.ReadOnly || !recLease.Memory || !recLease.New || recLease.Source != nil {
		t.Fatalf("records lease widened authority: %+v", recLease)
	}
	testutil.FailErr(t, "close records lease", recLease.Close())

	// Narrowing: omitting peer removes peer.db while keeping root.db and records.db.
	narrowed := pythonDatabases(ctx, f.Boundary, tc, allRoots[:1], "python", false)
	if narrowed == nil {
		t.Fatal("pythonDatabases returned nil for narrowed frame")
	}
	narrowDBs, err := narrowed(ctx, "exec-narrow")
	testutil.FailErr(t, "open python databases (narrowed)", err)
	if !slices.Equal(narrowDBs.Order, []string{"root.db", workspace.RecordsName}) {
		t.Fatalf("narrowed order = %v, want [root.db records.db]", narrowDBs.Order)
	}

	// No-root database frame: records.db remains available in Python and writes no session storage.
	_, noRootPrivate, noRootFrame, _ := recordsFixture(t, nil)
	noRootTC := tc
	noRootTC.Host.Databases = noRootFrame
	noRootTC.Source.Roots = tc.Source.Roots[:1]
	noRootProvider := pythonDatabases(ctx, f.Boundary, noRootTC, nil, "python", false)
	if noRootProvider == nil {
		t.Fatal("pythonDatabases returned nil for no-root frame")
	}
	noRootDBs, err := noRootProvider(ctx, "exec-noroot")
	testutil.FailErr(t, "open python databases (no root)", err)
	if !slices.Equal(noRootDBs.Order, []string{workspace.RecordsName}) {
		t.Fatalf("no-root order = %v, want [records.db]", noRootDBs.Order)
	}
	for _, dir := range []string{private, noRootPrivate} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("records mount wrote session storage %s: %v %v", dir, entries, err)
		}
	}
}
