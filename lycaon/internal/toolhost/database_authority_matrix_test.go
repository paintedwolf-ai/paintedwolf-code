package toolhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// TestDatabaseAuthorityMatrixParity exercises actual Python sqlite3 statements
// and independently provisioned command sqlite3 statements across every
// AskMode × SourceReadOnly × ProfileMutation × PythonWrites × {rw, ro, records}
// cell using an independent expected-decision truth table, verifying permitted
// committed effects, exact refusal classes, explicit records.db presence, and
// absence of staged or committed effects on refusal.
// ProtectedCopy is kept false here and reserved for joint SD07 verification;
// independent request-table commits are coordinated with PW04.
func TestDatabaseAuthorityMatrixParity(t *testing.T) {
	image, err := portablepython.DiscoverImageDir()
	testutil.FailErr(t, "discover verified guest", err)
	ctx := t.Context()
	py, err := portablepython.NewService(ctx, portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open guest", err)
	defer func() { testutil.FailErr(t, "close guest", py.Close(ctx)) }()

	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s-matrix", Actor: "agent"},
		Roots: []workspace.Root{
			{ID: "r-rw", Label: "writable", Authority: "v1", Visible: true},
			{ID: "r-ro", Label: "readonly", Authority: "v1", Visible: true, ReadOnly: true},
		},
	}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare private dir", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)

	roEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "ro effects", err)
	rwEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "rw effects", err)
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
		{ID: "prof-ro", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: roEffects},
		{ID: "prof-rw", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: rwEffects},
	})
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	reachCtx := toolreach.WithRequest(ctx, toolreach.Freeze(offered, plan).WithProgramTable(programs))

	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)

	workDir, otherDir := t.TempDir(), t.TempDir()
	roots := []pythondocuments.HostRootConfig{
		{ID: "r-rw", Dir: workDir},
		{ID: "r-ro", Dir: otherDir},
	}

	var rwEntry, roEntry workspace.Entry
	for _, e := range frame.Entries() {
		switch e.RootID() {
		case "r-rw":
			rwEntry = e
		case "r-ro":
			roEntry = e
		}
	}

	cellID := 0
	for _, askMode := range []bool{false, true} {
		for _, srcRO := range []bool{false, true} {
			for _, profMut := range []bool{false, true} {
				for _, pyWrites := range []bool{false, true} {
					cellID++
					cell := authorityMatrixCell{
						id:       cellID,
						askMode:  askMode,
						srcRO:    srcRO,
						profMut:  profMut,
						pyWrites: pyWrites,
					}
					name := fmt.Sprintf("ask=%t/srcRO=%t/profMut=%t/pyW=%t/copy=%t", cell.askMode, cell.srcRO, cell.profMut, cell.pyWrites, cell.protectedCopy)
					t.Run(name, func(t *testing.T) {
						verifyAuthorityMatrixCell(t, reachCtx, py, boundary, memory, frame, private, workDir, roots, rwEntry, roEntry, cell, name)
					})
				}
			}
		}
	}
}

type authorityMatrixCell struct {
	id            int
	askMode       bool
	srcRO         bool
	profMut       bool
	pyWrites      bool
	protectedCopy bool // Reserved false here; joint SD07 verification covers protected-copy states.
}

type committedDBSnapshot struct {
	schema      string
	tableExists bool
	rowCount    int
}

func readCommittedDBState(
	t *testing.T,
	reachCtx context.Context,
	tc tools.ToolContext,
	boundary *sandbox.Boundary,
	memory *toolcontract.ProgramMemory,
	frame *workspace.Frame,
	budget projectpaths.DatabaseBudget,
	dbName, table string,
	cellID int,
	phase string,
) committedDBSnapshot {
	t.Helper()
	roBroker, err := databaseBroker(reachCtx, tc, boundary, nil, memory, frame, sourceparse.New(), budget, fmt.Sprintf("read-%d-%s-%s", cellID, dbName, phase), false)
	testutil.FailErr(t, "open read broker", err)
	operand := filepath.Join(projectpaths.DatabaseDir(tc), dbName)
	var schemaOut bytes.Buffer
	_, err = shell.Run(reachCtx, shell.Invocation{
		Args:        []string{operand, "SELECT type,name,COALESCE(sql,'') FROM sqlite_master ORDER BY type,name"},
		Stdout:      &schemaOut,
		Broker:      roBroker,
		Budget:      budget,
		OperationID: fmt.Sprintf("chk-sch-%d-%s-%s", cellID, dbName, phase),
	})
	testutil.FailErr(t, "inspect committed full schema "+dbName, err)
	var out bytes.Buffer
	_, err = shell.Run(reachCtx, shell.Invocation{
		Args:        []string{operand, fmt.Sprintf("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='%s'", table)},
		Stdout:      &out,
		Broker:      roBroker,
		Budget:      budget,
		OperationID: fmt.Sprintf("chk-tbl-%d-%s-%s", cellID, dbName, phase),
	})
	testutil.FailErr(t, "inspect committed table "+dbName, err)
	tblCount, err := strconv.Atoi(strings.TrimSpace(out.String()))
	testutil.FailErr(t, "parse committed table count "+dbName, err)
	snap := committedDBSnapshot{schema: schemaOut.String(), tableExists: tblCount > 0}
	if !snap.tableExists {
		return snap
	}
	out.Reset()
	_, err = shell.Run(reachCtx, shell.Invocation{
		Args:        []string{operand, fmt.Sprintf("SELECT count(*) FROM %s WHERE cell=%d", table, cellID)},
		Stdout:      &out,
		Broker:      roBroker,
		Budget:      budget,
		OperationID: fmt.Sprintf("chk-row-%d-%s-%s", cellID, dbName, phase),
	})
	testutil.FailErr(t, "query committed row count "+dbName, err)
	rowCount, err := strconv.Atoi(strings.TrimSpace(out.String()))
	testutil.FailErr(t, "parse committed row count "+dbName, err)
	snap.rowCount = rowCount
	return snap
}

type authorityMatrixTarget struct {
	name     string
	wantCmd  bool
	wantPy   bool
	probeTag string
}

func verifyAuthorityMatrixPython(
	t *testing.T,
	reachCtx context.Context,
	py *portablepython.Service,
	boundary *sandbox.Boundary,
	memory *toolcontract.ProgramMemory,
	frame *workspace.Frame,
	budget projectpaths.DatabaseBudget,
	tc tools.ToolContext,
	roots []pythondocuments.HostRootConfig,
	cell authorityMatrixCell,
	name string,
	targets []authorityMatrixTarget,
) {
	t.Helper()
	dbFn := pythonDatabases(reachCtx, boundary, tc, roots, "python", cell.pyWrites)
	if dbFn == nil {
		t.Fatal("expected pythonDatabases callback")
	}
	dbs, err := dbFn(reachCtx, "inspect-"+name)
	testutil.FailErr(t, "inspect pythonDatabases", err)
	if recOp, hasRec := dbs.Roots[workspace.RecordsName]; !hasRec || recOp == "" || dbs.Writable[workspace.RecordsName] {
		t.Fatalf("records.db must be present and read-only in pythonDatabases: roots=%+v writable=%+v", dbs.Roots, dbs.Writable)
	}

	for _, target := range targets {
		before := readCommittedDBState(t, reachCtx, tc, boundary, memory, frame, budget, target.name, "py_probe", cell.id, "py-pre-"+target.probeTag)
		var code string
		if target.wantPy {
			code = fmt.Sprintf(`import os, sqlite3
from pathlib import Path
p = Path(os.environ["db"]) / %q
with sqlite3.connect(p) as db:
    db.execute("CREATE TABLE IF NOT EXISTS py_probe(cell INTEGER)")
    db.execute("INSERT INTO py_probe VALUES(?)", (%d,))
    db.commit()
`, target.name, cell.id)
		} else {
			code = fmt.Sprintf(`import os, sqlite3
from pathlib import Path
p = Path(os.environ["db"]) / %q
with sqlite3.connect(p) as db:
    try:
        db.execute("CREATE TABLE IF NOT EXISTS py_probe(cell INTEGER)")
    except sqlite3.DatabaseError as e:
        assert type(e) is sqlite3.DatabaseError and e.args == ("read_only",), f"unexpected refusal: {type(e).__name__}: {e!r}"
    else:
        raise AssertionError("expected read_only refusal")
`, target.name)
		}
		resp, err := py.ExecuteTool(reachCtx, portablepython.ToolRequest{
			ExecutionID: fmt.Sprintf("py-%d-%s", cell.id, target.probeTag),
			CallID:      fmt.Sprintf("py-%d-%s", cell.id, target.probeTag),
			SessionID:   "s-matrix",
			Actor:       tc.Identity.Agent,
			Roots:       roots,
			Databases:   dbFn,
			RawArgs:     map[string]any{"code": code},
		})
		testutil.FailErr(t, "execute python "+target.name, err)
		after := readCommittedDBState(t, reachCtx, tc, boundary, memory, frame, budget, target.name, "py_probe", cell.id, "py-post-"+target.probeTag)
		if target.wantPy {
			if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Refused != 0 || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
				t.Fatalf("permitted python write %s got clean=%t exit=%d stderr=%q refused=%d db=%+v", target.name, resp.CleanCompletion, resp.ExitCode, resp.Stderr, resp.Workspace.Refused, resp.Databases)
			}
			if !after.tableExists || after.rowCount != before.rowCount+1 {
				t.Fatalf("permitted python write did not commit row for %s: before=%+v after=%+v", target.name, before, after)
			}
		} else {
			if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Workspace.Refused != 1 {
				t.Fatalf("expected clean python read_only refusal (refused=1) on %s, got clean=%t exit=%d stderr=%q workspace=%+v", target.name, resp.CleanCompletion, resp.ExitCode, resp.Stderr, resp.Workspace)
			}
			if resp.Databases != nil {
				t.Fatalf("refused python write produced database settlement for %s: %+v", target.name, resp.Databases)
			}
			if after != before {
				t.Fatalf("refused python write mutated committed schema or rows for %s: before=%+v after=%+v", target.name, before, after)
			}
		}
	}
}

func verifyAuthorityMatrixCell(
	t *testing.T,
	reachCtx context.Context,
	py *portablepython.Service,
	boundary *sandbox.Boundary,
	memory *toolcontract.ProgramMemory,
	frame *workspace.Frame,
	private, workDir string,
	roots []pythondocuments.HostRootConfig,
	rwEntry, roEntry workspace.Entry,
	cell authorityMatrixCell,
	name string,
) {
	t.Helper()
	tc := tools.ToolContext{}
	tc.Identity.SessionID = "s-matrix"
	tc.Identity.Agent = "prof-ro"
	if cell.profMut {
		tc.Identity.Agent = "prof-rw"
	}
	tc.Host.SessionScratchDir = workDir
	tc.Host.Databases = frame
	tc.Source.AskMode = cell.askMode
	tc.Source.ReadOnly = cell.srcRO
	tc.Source.ActiveRootID = "r-rw"
	tc.Source.ProjectSourceBranch = sourcebranch.Trunk
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-rw", Path: workDir, IsPrimary: true},
		{ID: "r-ro", Path: roots[1].Dir},
	}

	// Independent expected truth table (never calling databaseWrites).
	wantCmdRW := !cell.askMode && !cell.srcRO && cell.profMut
	wantPyRW := wantCmdRW && cell.pyWrites

	// 1. Independently provisioned command route via databaseOperation + databaseBroker.
	paths, err := projectpaths.NewProgramPaths(reachCtx, boundary, tc, workDir)
	testutil.FailErr(t, "program paths", err)
	op := databaseOperation(boundary, nil, memory, paths)
	budget := projectpaths.DatabaseBudget{Memory: memory}
	targets := []authorityMatrixTarget{
		{rwEntry.Name, wantCmdRW, wantPyRW, "rw"},
		{roEntry.Name, false, false, "ro"},
		{workspace.RecordsName, false, false, "rec"},
	}

	for _, target := range targets {
		before := readCommittedDBState(t, reachCtx, tc, boundary, memory, frame, budget, target.name, "cmd_probe", cell.id, "cmd-pre-"+target.probeTag)
		operand := filepath.Join(projectpaths.DatabaseDir(tc), target.name)
		sqlStmt := fmt.Sprintf("CREATE TABLE IF NOT EXISTS cmd_probe(cell INTEGER); INSERT INTO cmd_probe VALUES(%d)", cell.id)
		argv := commandprogram.Fields{
			{Value: "sqlite3"},
			{Value: operand},
			{Value: sqlStmt},
		}
		mode, ok := op.SelectMode(reachCtx, argv)
		if !ok {
			t.Fatalf("command SelectMode failed for %s", target.name)
		}
		cmdAllow := mode == "session" && !tc.Source.ReadOnly && !tc.Source.AskMode
		cmdBroker, err := databaseBroker(reachCtx, tc, boundary, nil, memory, frame, sourceparse.New(), budget, fmt.Sprintf("cmd-%d-%s", cell.id, target.probeTag), cmdAllow)
		testutil.FailErr(t, "provision command broker", err)
		cmdInv := shell.Invocation{
			Args:        []string{operand, sqlStmt},
			Broker:      cmdBroker,
			Budget:      budget,
			OperationID: fmt.Sprintf("cmd-run-%d-%s", cell.id, target.probeTag),
		}
		if entry, lookupErr := frame.Lookup(target.name); lookupErr == nil {
			cmdInv.AdmitWrite = frame.WriteGate(entry, cmdInv.Args).Admit
		}
		_, cmdErr := shell.Run(reachCtx, cmdInv)
		after := readCommittedDBState(t, reachCtx, tc, boundary, memory, frame, budget, target.name, "cmd_probe", cell.id, "cmd-post-"+target.probeTag)
		if target.wantCmd {
			testutil.FailErr(t, "permitted command write "+target.name, cmdErr)
			if !after.tableExists || after.rowCount != before.rowCount+1 {
				t.Fatalf("permitted command write did not commit row for %s: before=%+v after=%+v", target.name, before, after)
			}
		} else {
			if cmdErr == nil {
				t.Fatalf("command write unexpectedly succeeded for read-only target %s", target.name)
			}
			if kind := shell.Kind(cmdErr); kind != shell.ReadOnly {
				t.Fatalf("command write %s error = %v (kind=%q), want ReadOnly", target.name, cmdErr, kind)
			}
			if after != before {
				t.Fatalf("refused command write mutated committed schema or rows for %s: before=%+v after=%+v", target.name, before, after)
			}
		}
	}

	// 2. Actual Python sqlite3 execution via portablepython.Service.
	verifyAuthorityMatrixPython(t, reachCtx, py, boundary, memory, frame, budget, tc, roots, cell, name, targets)

	entries, err := os.ReadDir(filepath.Join(private, "staged"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read staged directory for %s: %v", name, err)
	}
	if len(entries) != 0 {
		t.Fatalf("unexpected staged images remaining for %s: %d", name, len(entries))
	}
}
