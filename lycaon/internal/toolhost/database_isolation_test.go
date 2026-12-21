package toolhost

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// Exercise both the virtual spelling and an independently discovered live
// backing file. A missing database or a globally read-only fixture cannot pass.
func protectSavedDatabase(t *testing.T, f *programtest.Fixture, dir string) func(*testing.T) {
	t.Helper()
	snapshot := func() map[string][32]byte {
		entries, err := os.ReadDir(dir)
		testutil.FailErr(t, "database inventory", err)
		result := make(map[string][32]byte)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			testutil.FailErr(t, "database image", err)
			result[entry.Name()] = sha256.Sum256(raw)
		}
		return result
	}
	before := snapshot()
	assertSame := func(t *testing.T) {
		t.Helper()
		after := snapshot()
		if !maps.Equal(after, before) {
			for path, initial := range before {
				if now := after[path]; initial != now {
					t.Errorf("private file ledger=%t suffix=%s changed %x -> %x", path == "bindings.sqlite", filepath.Ext(path), initial, now)
				}
			}
			t.Fatalf("private set %d -> %d", len(before), len(after))
		}
	}
	var payload string
	for name := range before {
		if filepath.Ext(name) == ".sqlite" && name != "bindings.sqlite" {
			if payload != "" {
				t.Fatal("ambiguous root storage")
			}
			payload = filepath.Join(dir, name)
		}
	}
	if payload == "" {
		t.Fatal("missing durable root")
	}
	t.Run("protected-paths", func(t *testing.T) {
		archive, err := os.Create(filepath.Join(f.ScratchDir, "replacement.zip"))
		testutil.FailErr(t, "archive", err)
		w := zip.NewWriter(archive)
		item, err := w.Create("root.db")
		testutil.FailErr(t, "entry", err)
		const marker = "ordinary scratch bytes"
		_, err = item.Write([]byte(marker))
		testutil.FailErr(t, "contents", err)
		testutil.FailErr(t, "seal", w.Close())
		testutil.FailErr(t, "close", archive.Close())
		ordinary := filepath.Join(f.ScratchDir, "root.db")
		success := callComposedProgram(t, f, `unzip -q -d "$scratch" "$scratch/replacement.zip"`)
		restored, err := os.ReadFile(ordinary)
		if err != nil || string(restored) != marker || success.Status != 0 {
			t.Fatalf("unpack control %+v %v", success, err)
		}
		launches := func() int {
			var count int
			testutil.FailErr(t, "device receipts", f.Database.QueryRowContext(t.Context(), `SELECT count(*) FROM invocation_program_executions WHERE native_command='external'`).Scan(&count))
			return count
		}
		prior := launches()
		for i, source := range []string{
			`unzip -o -q -d "$db" "$scratch/replacement.zip"`,
			`chmod 644 "$db/root.db"`,
			`mv "$scratch/root.db" "$db/root.db"`,
			`rm -r "$db"`,
			`cp "$db/root.db" "$scratch/image"`,
			`ln -r "$db/root.db" "$scratch/link"`,
			`ln -s root.db "$db/link"`,
			`printf bytes > "$db/root.db-journal"`,
			fmt.Sprintf("cat '%s'", payload),
			fmt.Sprintf("printf bytes > '%s'", payload),
			fmt.Sprintf("sqlite3 -readonly '%s' '.tables'", payload),
		} {
			raw, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "expected a settled path refusal", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "refusal", json.Unmarshal([]byte(raw), &out))
			verb := strings.Fields(source)[0]
			want, status := "COMMAND_OPERAND_INVALID", 2
			if verb == "printf" {
				// The redirection fails during preflight.
				status = 1
			}
			if verb == "sqlite3" {
				want = "COMMAND_DATABASE_STOPPED"
			}
			t.Logf("probe %d source=%s status=%d stop=%s executed=%d", i, verb, out.Status, out.StopCode, out.ExecutedChildren)
			if out.Status != status || out.StopCode != want || out.ExecutedChildren != 0 || out.CompletedEffects != 0 || out.UncertainEffects != 0 || out.NativeGaps != 0 {
				t.Fatalf("probe %d succeeded or used an unrelated refusal", i)
			}
			if launches() != prior {
				t.Fatalf("probe %d reached a raw process", i)
			}
			assertSame(t)
		}
		for _, name := range []string{"image", "link"} {
			if _, err := os.Lstat(filepath.Join(f.ScratchDir, name)); !os.IsNotExist(err) {
				t.Fatal("private data copied or linked")
			}
		}
		restored, err = os.ReadFile(ordinary)
		if err != nil || string(restored) != marker {
			t.Fatal("ordinary namesake changed")
		}
	})
	return assertSame
}


type freshnessRoutes struct {
	f      *programtest.Fixture
	ctx    context.Context
	runPy  func(t *testing.T, code string) portablepython.ToolResponse
	hasPy  bool
	rootID string
}

func newFreshnessRoutes(t *testing.T) *freshnessRoutes {
	t.Helper()
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	t.Setenv(prompts.DatabaseTrialEnv, string(prompts.DatabaseWorked))
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	home := t.TempDir()
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "root", f.Dir)
	_, err := f.Database.ExecContext(ctx, "UPDATE project_roots SET variable=label WHERE project_id=? AND kind!='outside'", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "assign project variable", err)
	_, err = f.Database.ExecContext(ctx, "UPDATE sessions SET scratch_name='freshness2' WHERE id=?", f.Session)
	testutil.FailErr(t, "folder assignment", err)

	sessions := sessionstore.NewSQL(f.Database).Sessions
	sess, err := sessions.SetMode(ctx, f.Session, api.SessionModeAgent)
	testutil.FailErr(t, "agent mode", err)
	registry := project.NewSQLRegistry(f.Database)
	svc := sessionscope.New(sessions)
	svc.SetProjects(registry)
	folders := scratch.New(home)
	folders.BindNames(sessions)
	testutil.FailErr(t, "install namespace", svc.BindDatabases(ctx, folders, f.Boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close database views", svc.CloseDatabases()) })

	life := new(execution.Lifetime)
	life.SetScratch(folders)
	tcSvc := toolcontext.New(sessions, nil, svc, limits.New(settings.SessionLimits{}, svc), profiles.New(sessions, nil, svc), nil, life)
	tcSvc.SetProjects(registry)
	f.Configure = func(tc *tools.ToolContext) {
		live, err := tcSvc.Build(ctx, sess, tc.ProfileID(), inject.Machine{ProfileID: tc.ProfileID()})
		testutil.FailErr(t, "tool context", err)
		tc.Source.Roots = live.Source.Roots
		tc.Source.ActiveRootID = live.Source.ActiveRootID
		tc.Source.ReadOnly = false
		tc.Source.AskMode = false
		tc.Host.Databases = live.Host.Databases
	}

	routes := &freshnessRoutes{f: f, ctx: ctx, rootID: "root"}
	image, imgErr := portablepython.DiscoverImageDir()
	if imgErr != nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" || os.Getenv(portablepython.EnvImageDir) != "" {
			testutil.FailErr(t, "discover portable python image", imgErr)
		}
		return routes
	}
	py, err := portablepython.NewService(ctx, portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open portable python", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable python", py.Close(context.Background())) })
	runner := &portablePythonRunner{boundary: f.Boundary}
	commands := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Programs: f.Runtime}}
	commands.SetPortablePython(py)
	commands.setProgramExecutor(f.Runtime.Executor)
	svc.BindDatabasePython(py.WorkspaceAvailable, tcSvc.DatabasePythonReady)
	profile := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true, "python": true}, CommandEffects: toolcontract.AllCommandEffects()}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	t.Cleanup(func() { f.Boundary.SetProfileSource(nil) })

	routes.hasPy = true
	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	pyCtx := toolreach.WithRequest(ctx, toolreach.Freeze(offered, plan).WithProgramTable(programs))
	routes.runPy = func(t *testing.T, code string) portablepython.ToolResponse {
		t.Helper()
		raw, err := f.Invoke(t, pyCtx, "python", map[string]any{"code": code}, runner.Run)
		testutil.FailErr(t, "python invoke", err)
		var out portablepython.ToolResponse
		testutil.FailErr(t, "decode python response", json.Unmarshal([]byte(raw), &out))
		if out.ExitCode != 0 || !out.CleanCompletion {
			t.Fatalf("unclean python execution: %s", raw)
		}
		return out
	}
	return routes
}

func (r *freshnessRoutes) runSQL(t *testing.T, sql string) command.ProgramOutcome {
	t.Helper()
	raw, err := r.f.Call(t, r.ctx, `sqlite3 "$db/root.db" "`+sql+`"`)
	if err != nil {
		t.Fatalf("sqlite3 %s: %v (%s)", sql, err, raw)
	}
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode sqlite3 outcome", json.Unmarshal([]byte(raw), &out))
	if out.Status != 0 {
		t.Fatalf("sqlite3 non-zero status for %s: %+v", sql, out)
	}
	return out
}

func (r *freshnessRoutes) assertAllRoutesMatch(t *testing.T, step string, wantFiles, wantCalls, wantHunkPaths []string) {
	t.Helper()
	// 1. Managed sqlite3 command route.
	sqlFiles := nonEmptyLines(r.runSQL(t, "SELECT path FROM files ORDER BY path").Stdout)
	sqlCalls := nonEmptyLines(r.runSQL(t, "SELECT path || '|' || callee FROM calls WHERE callee='Target' ORDER BY path, line").Stdout)
	if !slices.Equal(sqlFiles, wantFiles) || !slices.Equal(sqlCalls, wantCalls) {
		t.Fatalf("%s sqlite3 mismatch: files=%v (want %v) calls=%v (want %v)", step, sqlFiles, wantFiles, sqlCalls, wantCalls)
	}

	// 2. Managed Portable Python sqlite3 guest route (when staged).
	if r.hasPy {
		pyCode := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    files = [r[0] for r in db.execute("SELECT path FROM files ORDER BY path")]
    calls = [f"{r[0]}|{r[1]}" for r in db.execute("SELECT path, callee FROM calls WHERE callee='Target' ORDER BY path, line")]
print("FILES:" + ",".join(files))
print("CALLS:" + ",".join(calls))
`
		pyOut := r.runPy(t, pyCode)
		if pyOut.Workspace.Partial != 0 || pyOut.Workspace.Refused != 0 {
			t.Fatalf("%s python workspace incomplete: %+v", step, pyOut.Workspace)
		}
		wantPy := "FILES:" + strings.Join(wantFiles, ",") + "\nCALLS:" + strings.Join(wantCalls, ",") + "\n"
		if pyOut.Stdout != wantPy {
			t.Fatalf("%s python mismatch:\ngot:  %q\nwant: %q", step, pyOut.Stdout, wantPy)
		}
	}

	// 3. Edit preview route (howl.edit_plans + howl.edit_hunks via rename_requests).
	req := r.runSQL(t, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'RenamedTarget' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Target'")
	if req.CompletedEffects == 0 {
		t.Fatalf("%s edit preview request lacked a receipt: %+v", step, req)
	}
	planOut := strings.TrimSpace(r.runSQL(t, "SELECT state || '|' || changed_files || '|' || (SELECT count(*) FROM howl.edit_hunks h WHERE h.plan_id = p.plan_id) FROM howl.edit_plans p WHERE p.state = 'ready' LIMIT 1").Stdout)
	wantChangedFiles := len(uniqueSorted(wantHunkPaths))
	wantPlan := "ready|" + strconv.Itoa(wantChangedFiles) + "|" + strconv.Itoa(len(wantHunkPaths))
	if planOut != wantPlan {
		t.Fatalf("%s edit preview plan = %q, want %q", step, planOut, wantPlan)
	}
	hunkPaths := nonEmptyLines(r.runSQL(t, "SELECT h.path FROM howl.edit_hunks h WHERE h.plan_id = (SELECT plan_id FROM howl.edit_plans WHERE state = 'ready' LIMIT 1) ORDER BY h.path, h.ordinal").Stdout)
	if !slices.Equal(hunkPaths, wantHunkPaths) {
		t.Fatalf("%s edit preview hunk paths = %v, want %v", step, hunkPaths, wantHunkPaths)
	}
}

func TestDatabaseFreshnessAcrossRoutesUnderWithheldDelivery(t *testing.T) {
	r := newFreshnessRoutes(t)
	ctx := r.ctx
	root := r.f.Dir
	write := func(rel, text string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o700))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(text), 0o600))
	}
	const (
		baseSrc = "package src\n\nfunc Target() {}\n"
		useV1   = "package src\n\nfunc Use() { Target() }\n"
		useV2   = "package src\n\nfunc UseTwice() { Target(); Target() }\n"
	)
	write(".gitignore", "ignored/\n")
	write("base.go", baseSrc)
	write("ignored/skip.go", "package src\nfunc Ignored() { Target() }\n")

	// Watch the fixture root (complete coverage), warm the process catalog with
	// only base.go, then deterministically withhold delivery with a 1-hour debounce.
	repochangetest.Watch(t, root)
	if !repochange.Coverage(root).Complete {
		t.Fatal("expected complete watch coverage for fixture root")
	}
	roots := []sourcecatalog.Root{{ID: r.rootID, Path: root}}
	_, err := sourcecatalog.Process().Snapshot(ctx, testdbseed.DefaultProjectID, roots)
	testutil.FailErr(t, "warm process catalog", err)

	restoreDebounce := sync.OnceFunc(repochange.UseDebounce(ctx, time.Hour))
	t.Cleanup(restoreDebounce)

	// 1. External create adding a second-file call reference.
	write("usage.go", useV1)
	// Confirm delivery is genuinely withheld before the routes run: catalog is
	// still StateReady (!Moving, !Refreshing) at the stale pre-mutation generation.
	snap, err := sourcecatalog.Process().Observe(ctx, testdbseed.DefaultProjectID, roots)
	testutil.FailErr(t, "observe withheld catalog", err)
	if snap.State != sourcecatalog.StateReady || snap.Moving || snap.Refreshing {
		t.Fatalf("withheld catalog state=%v moving=%v refreshing=%v, want StateReady/false/false", snap.State, snap.Moving, snap.Refreshing)
	}
	var staleGo []string
	testutil.FailErr(t, "walk withheld catalog", snap.Walk(ctx, r.rootID, ".", func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
		if !e.IsDir && filepath.Ext(e.Path) == ".go" {
			staleGo = append(staleGo, e.Path)
		}
		return sourcecatalog.WalkContinue
	}))
	slices.Sort(staleGo)
	if !slices.Equal(staleGo, []string{"base.go", "ignored/skip.go"}) {
		t.Fatalf("withheld catalog unexpectedly saw mutation: %v", staleGo)
	}

	r.assertAllRoutesMatch(t, "create",
		[]string{"base.go", "usage.go"},
		[]string{"usage.go|Target"},
		[]string{"base.go", "usage.go"},
	)

	// Stable narrow-to-wide access on the same connection/view for both sqlite3
	// and Python (verifies Darwin/unproven continuation preserves multi-statement
	// and cursor access across narrow FilesAt and wide Files).
	narrowToWideSQL := "SELECT path FROM files WHERE path='base.go';" +
		"SELECT path FROM files WHERE path='absent.go';" +
		"SELECT path FROM files WHERE path='usage.go';" +
		"SELECT path FROM files ORDER BY path;" +
		"SELECT path || '|' || callee FROM calls WHERE callee='Target' ORDER BY path, line;"
	ntwOut := r.runSQL(t, narrowToWideSQL)
	wantNTW := "base.go\nusage.go\nbase.go\nusage.go\nusage.go|Target\n"
	if ntwOut.Stdout != wantNTW {
		t.Fatalf("sqlite3 narrow-to-wide = %q, want %q", ntwOut.Stdout, wantNTW)
	}
	if r.hasPy {
		pyNTW := r.runPy(t, `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    a = [r[0] for r in db.execute("SELECT path FROM files WHERE path='base.go'")]
    m = [r[0] for r in db.execute("SELECT path FROM files WHERE path='absent.go'")]
    b = [r[0] for r in db.execute("SELECT path FROM files WHERE path='usage.go'")]
    all_f = [r[0] for r in db.execute("SELECT path FROM files ORDER BY path")]
    calls = [f"{r[0]}|{r[1]}" for r in db.execute("SELECT path, callee FROM calls WHERE callee='Target'")]
print(a, m, b, all_f, calls)
`)
		wantPyNTW := "['base.go'] [] ['usage.go'] ['base.go', 'usage.go'] ['usage.go|Target']\n"
		if pyNTW.Stdout != wantPyNTW || pyNTW.Workspace.Partial != 0 || pyNTW.Workspace.Refused != 0 {
			t.Fatalf("python narrow-to-wide = %q (%+v), want %q", pyNTW.Stdout, pyNTW.Workspace, wantPyNTW)
		}
	}

	// 2. External replacement adding a second call site in usage.go.
	write("usage.go", useV2)
	r.assertAllRoutesMatch(t, "replace",
		[]string{"base.go", "usage.go"},
		[]string{"usage.go|Target", "usage.go|Target"},
		[]string{"base.go", "usage.go", "usage.go"},
	)

	// 3. External move usage.go -> moved.go.
	testutil.FailErr(t, "rename usage.go", os.Rename(filepath.Join(root, "usage.go"), filepath.Join(root, "moved.go")))
	r.assertAllRoutesMatch(t, "move",
		[]string{"base.go", "moved.go"},
		[]string{"moved.go|Target", "moved.go|Target"},
		[]string{"base.go", "moved.go", "moved.go"},
	)

	// 4. External unlink of moved.go must stay complete (status=0, no partial).
	testutil.FailErr(t, "unlink moved.go", os.Remove(filepath.Join(root, "moved.go")))
	r.assertAllRoutesMatch(t, "unlink",
		[]string{"base.go"},
		nil,
		[]string{"base.go"},
	)
}

func nonEmptyLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(s), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func uniqueSorted(in []string) []string {
	cp := slices.Clone(in)
	slices.Sort(cp)
	return slices.Compact(cp)
}
