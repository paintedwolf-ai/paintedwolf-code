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
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// Python and shell statements must get the same decision in every combination
// of ask mode, source access, profile permission and database. The expected
// decision comes from a separate truth table.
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
					name := fmt.Sprintf("ask=%t/srcRO=%t/profMut=%t/pyW=%t", cell.askMode, cell.srcRO, cell.profMut, cell.pyWrites)
					t.Run(name, func(t *testing.T) {
						verifyAuthorityMatrixCell(t, reachCtx, py, boundary, memory, frame, private, workDir, roots, rwEntry, roEntry, cell, name)
					})
				}
			}
		}
	}
}

type authorityMatrixCell struct {
	id       int
	askMode  bool
	srcRO    bool
	profMut  bool
	pyWrites bool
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
	refusal  shell.ErrorKind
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
	dbs := dbFn(reachCtx, "inspect-"+name)
	testutil.FailErr(t, "inspect pythonDatabases", dbs.Fault)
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
    except sqlite3.ReadOnlyError as e:
        assert e.host_code == %q, f"unexpected refusal: {e!r}"
    else:
        raise AssertionError("expected a refusal")
`, target.name, projectpaths.DatabaseStop(target.refusal, nil, shell.Result{}).Code)
		}
		resp, err := py.ExecuteTool(reachCtx, portablepython.ToolRequest{
			ExecutionID: fmt.Sprintf("py-%d-%s", cell.id, target.probeTag),
			CallID:      fmt.Sprintf("py-%d-%s", cell.id, target.probeTag),
			SessionID:   "s-matrix",
			Actor:       tc.Identity.Agent,
			Roots:       roots,
			Databases:   portablepython.DatabaseAccess{Open: dbFn},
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
	tc.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(nil, settingstest.EmptySources())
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
	op := databaseOperation(boundary, nil, memory, paths, shell.NewCopyState())
	budget := projectpaths.DatabaseBudget{Memory: memory}
	targets := []authorityMatrixTarget{
		{rwEntry.Name, wantCmdRW, wantPyRW, shell.ReadOnly, "rw"},
		{roEntry.Name, false, false, shell.ReadOnly, "ro"},
		{workspace.RecordsName, false, false, shell.RecordsReadOnly, "rec"},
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
			cmdInv.AdmitWrite = frame.WriteGate(entry, cmdInv.Args, nil).Admit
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
			if kind := shell.Kind(cmdErr); kind != target.refusal {
				t.Fatalf("command write %s error = %v (kind=%q), want %q", target.name, cmdErr, kind, target.refusal)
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

// Database write authority, shared by the command and Python staging, holds
// only when no source restriction applies and the profile allows mutation.
func TestDatabaseWriteAuthority(t *testing.T) {
	for _, missing := range []string{"none", "ask", "source-read-only", "mutation", "profile"} {
		t.Run(missing, func(t *testing.T) {
			classes := []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly}
			if missing != "mutation" {
				classes = append(classes, toolcontract.CommandMutation)
			}
			effects, err := toolcontract.NewCommandEffects(classes...)
			testutil.FailErr(t, "effects", err)
			boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "implement", Tools: map[string]bool{"command": true}, CommandEffects: effects}})
			var tc tools.ToolContext
			tc.Identity.Agent = "implement"
			if missing == "profile" {
				tc.Identity.Agent = "unknown"
			}
			tc.Source.AskMode = missing == "ask"
			tc.Source.ReadOnly = missing == "source-read-only"
			if got := databaseWrites(t.Context(), boundary, tc); got != (missing == "none") {
				t.Fatalf("write authority %t", got)
			}
		})
	}
}

type pythonWriteFixture struct {
	ctx      context.Context
	registry *databaseRegistry
	frame    *workspace.Frame
	open     func(context.Context, string) portablepython.Databases
	entries  map[string]workspace.Entry
}

// newPythonWriteFixture offers Python two writable roots and one read-only
// root under a profile that allows database changes.
func newPythonWriteFixture(t *testing.T) pythonWriteFixture {
	t.Helper()
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s1", Actor: "implement"},
		Roots: []workspace.Root{
			{ID: "r-rw", Label: "writable", Authority: "v1", Visible: true},
			{ID: "r-ro", Label: "readonly", Authority: "v1", Visible: true, ReadOnly: true},
			{ID: "r-rw2", Label: "second", Authority: "v1", Visible: true},
		},
	}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare private dir", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)

	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "effects", err)
	profile := sandbox.ToolProfile{
		ID:             "implement",
		Tools:          map[string]bool{"command": true, "python": true},
		CommandEffects: effects,
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{profile})
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	reachCtx := toolreach.WithRequest(ctx, toolreach.Freeze(offered, plan).WithProgramTable(programs))

	workDir := t.TempDir()
	tc := tools.ToolContext{}
	tc.Identity.SessionID = "s1"
	tc.Identity.Agent = "implement"
	tc.Host.SessionScratchDir = workDir
	tc.Host.Databases = frame
	tc.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(nil, settingstest.EmptySources())
	tc.Source.ActiveRootID = "r-rw"
	tc.Source.ProjectSourceBranch = sourcebranch.Trunk
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-rw", Path: workDir, IsPrimary: true},
		{ID: "r-ro", Path: workDir},
		{ID: "r-rw2", Path: workDir},
	}

	roots := []pythondocuments.HostRootConfig{
		{ID: "r-rw", Dir: workDir},
		{ID: "r-ro", Dir: workDir},
		{ID: "r-rw2", Dir: workDir},
	}
	fn := pythonDatabases(reachCtx, boundary, tc, roots, "python", true)
	if fn == nil {
		t.Fatal("expected pythonDatabases callback")
	}
	fx := pythonWriteFixture{ctx: reachCtx, registry: reg, frame: frame, open: fn, entries: map[string]workspace.Entry{}}
	for _, e := range frame.Entries() {
		fx.entries[e.RootID()] = e
	}
	return fx
}

func TestPythonDatabasesAdmitWrite(t *testing.T) {
	fx := newPythonWriteFixture(t)
	reachCtx, reg := fx.ctx, fx.registry
	dbs := fx.open(reachCtx, "exec-admit-1")
	testutil.FailErr(t, "open databases", dbs.Fault)
	if dbs.OperationID != "exec-admit-1" || dbs.AdmitWrite == nil {
		t.Fatalf("unexpected Databases metadata: op=%q admit=%v", dbs.OperationID, dbs.AdmitWrite != nil)
	}

	rwEntry, roEntry := fx.entries["r-rw"], fx.entries["r-ro"]
	if rwEntry.Name == "" || roEntry.Name == "" {
		t.Fatalf("missing expected entries: rw=%+v ro=%+v", rwEntry, roEntry)
	}

	// Refuses unknown root, read-only root, mismatched RootID, and empty Digest.
	for _, tcCase := range []struct {
		name string
		root string
		w    shell.Write
	}{
		{name: "unknown_root", root: "missing.db", w: shell.Write{RootID: rwEntry.Key, Digest: "d1"}},
		{name: "readonly_root", root: roEntry.Name, w: shell.Write{RootID: roEntry.Key, Digest: "d1"}},
		{name: "wrong_root_id", root: rwEntry.Name, w: shell.Write{RootID: "other", Digest: "d1"}},
		{name: "empty_digest", root: rwEntry.Name, w: shell.Write{RootID: rwEntry.Key}},
	} {
		if err := dbs.AdmitWrite(reachCtx, tcCase.root, tcCase.w); !errors.Is(err, workspace.ErrUnavailable) {
			t.Fatalf("%s: expected ErrUnavailable, got %v", tcCase.name, err)
		}
	}

	// Admits a valid write on the writable root and reuses the cached gate.
	validWrite := shell.Write{RootID: rwEntry.Key, Digest: "sha256:valid"}
	testutil.FailErr(t, "admit valid write", dbs.AdmitWrite(reachCtx, rwEntry.Name, validWrite))
	testutil.FailErr(t, "admit cached gate", dbs.AdmitWrite(reachCtx, rwEntry.Name, validWrite))

	// Refuses after frame authority is invalidated.
	reg.Roots[0].Authority = "v2"
	if err := dbs.AdmitWrite(reachCtx, rwEntry.Name, validWrite); err == nil {
		t.Fatal("expected refusal after root authority changed")
	}
}

// Approving a change asks for the program to run again, which is a new
// execution. The approval must fit that run once, for that exact change, and
// survive a run in which another database still needed a person.
func TestPythonApprovalAcrossExecutions(t *testing.T) {
	fx := newPythonWriteFixture(t)
	execution := 0
	run := func(writes ...shell.Write) error {
		execution++
		dbs := fx.open(fx.ctx, fmt.Sprintf("execution-%d", execution))
		testutil.FailErr(t, "open databases", dbs.Fault)
		defer dbs.Close()
		for _, w := range writes {
			for _, e := range fx.entries {
				if e.Key != w.RootID {
					continue
				}
				if err := dbs.AdmitWrite(fx.ctx, e.Name, w); err != nil {
					dbs.RestoreApprovals(fx.ctx)
					return err
				}
			}
		}
		return nil
	}
	change := func(root, digest string) shell.Write {
		return shell.Write{RootID: fx.entries[root].Key, Digest: digest, Generation: 1, Destructive: true, Objects: []string{"t"}, Effects: map[string]schema.WriteEffect{"t": schema.EffectUpdate}}
	}
	approve := func(root string) {
		t.Helper()
		e := fx.entries[root]
		pending, err := fx.frame.PendingWrites(fx.ctx, e, 1, nil)
		testutil.FailErr(t, "pending", err)
		if len(pending) != 1 {
			t.Fatalf("%d requests for one change", len(pending))
		}
		_, err = fx.frame.DecideWrite(fx.ctx, e, 1, pending[0].ID, pending[0].Digest, true, nil)
		testutil.FailErr(t, "approve", err)
	}
	waits := func(when string, err error) {
		t.Helper()
		if !errors.Is(err, shell.ErrReviewPending) {
			t.Fatalf("%s: %v, want a request for approval", when, err)
		}
	}
	first, second := change("r-rw", "one"), change("r-rw2", "two")
	waits("first run", run(first, second))
	waits("same change before a decision", run(first, second))
	approve("r-rw")
	waits("second database", run(first, second))
	approve("r-rw2")
	testutil.FailErr(t, "both approved", run(first, second))
	waits("replay", run(first))
	approve("r-rw")
	waits("another change", run(change("r-rw", "other")))
	testutil.FailErr(t, "approved change after another was refused", run(first))
}

// TestPythonValidatesConsumedRoots detaches one root of several: work that
// used it loses its authority, and work that did not keeps its own.
func TestPythonValidatesConsumedRoots(t *testing.T) {
	fx := newPythonWriteFixture(t)
	dbs := fx.open(fx.ctx, "exec-consumed")
	testutil.FailErr(t, "open databases", dbs.Fault)
	defer dbs.Close()
	kept, lost := fx.entries["r-rw"].Name, fx.entries["r-rw2"].Name
	testutil.FailErr(t, "both attached", dbs.Validate(fx.ctx, kept, lost))
	var roots []workspace.Root
	for _, root := range fx.registry.Roots {
		if root.ID != "r-rw2" {
			roots = append(roots, root)
		}
	}
	fx.registry.Roots = roots
	testutil.FailErr(t, "nothing used yet", dbs.Validate(fx.ctx))
	testutil.FailErr(t, "unrelated root detached", dbs.Validate(fx.ctx, kept))
	for _, used := range [][]string{{lost}, {kept, lost}, {"unknown.db"}} {
		if dbs.Validate(fx.ctx, used...) == nil {
			t.Fatalf("%v kept its authority", used)
		}
	}
}
