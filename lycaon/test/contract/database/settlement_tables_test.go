package database

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// A settlement under way holds the content of files the program has not written
// yet. No session database an agent can open names its tables or answers from them.
func TestSettlementStateIsNotQueryable(t *testing.T) {
	const content = "content-of-an-unwritten-file"
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare", os.MkdirAll(private, 0o700))
	d := workspace.NewDirectory(private, nil)
	defer func() { testutil.FailErr(t, "close databases", d.Close()) }()
	area, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)
	f.Configure = func(tc *tools.ToolContext) { tc.Host.Databases = area }

	testutil.FailErr(t, "save settlement", portablepython.NewSettlementStore(f.Database).Begin(ctx, portablepython.SettlementDecision{
		ExecutionID: "under-way",
		Scope:       portablepython.SettlementScope{SessionID: f.Session},
		Decision:    portablepython.DatabaseCommitting,
	}, []pythondocuments.StagedFileMutation{{
		Operation: "write",
		Target:    pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "a.txt"},
		Data:      []byte(content),
	}}))
	rows, err := f.Database.QueryContext(ctx, `SELECT m.name FROM sqlite_master m WHERE m.type = 'table' AND m.name LIKE 'python_settlement%'`)
	testutil.FailErr(t, "list settlement tables", err)
	var tables []string
	for rows.Next() {
		var name string
		testutil.FailErr(t, "scan table", rows.Scan(&name))
		tables = append(tables, name)
	}
	testutil.FailErr(t, "read tables", rows.Err())
	testutil.FailErr(t, "close tables", rows.Close())
	if len(tables) == 0 {
		t.Fatal("the session store has no settlement tables")
	}
	var held int
	testutil.FailErr(t, "count content", f.Database.QueryRowContext(ctx, `SELECT count(*) FROM python_settlement_steps WHERE content = ?`, []byte(content)).Scan(&held))
	if held != 1 {
		t.Fatalf("%d settlement steps hold the content, want 1", held)
	}

	for _, name := range []string{workspace.RecordsName, "root.db"} {
		open := `sqlite3 -readonly "$db/` + name + `" `
		listed := callComposedProgram(t, f, open+`"SELECT name, sql FROM sqlite_master"`)
		if listed.Status != 0 {
			t.Fatalf("%s: listing its relations failed: %+v", name, listed)
		}
		for _, table := range tables {
			if strings.Contains(listed.Stdout, table) {
				t.Errorf("%s lists %s", name, table)
			}
			for _, relation := range []string{table, "main." + table} {
				read := callComposedProgram(t, f, open+`"SELECT * FROM `+relation+`"`)
				if read.Status == 0 || strings.Contains(read.Stdout+read.Stderr, content) {
					t.Errorf("%s answers from %s: %+v", name, relation, read)
				}
			}
		}
	}
}
