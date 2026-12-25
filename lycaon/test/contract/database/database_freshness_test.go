package database

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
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
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

type freshnessRoutes struct {
	f         *databaseFixture
	ctx       context.Context
	runPy     func(t *testing.T, code string) portablepython.ToolResponse
	rootID    string
	seenPlans map[string]bool
}

type routeOracle struct {
	files        []string
	calls        []string
	hunks        []string
	changedFiles int
}

type capturedPreview struct {
	planID       string
	state        string
	reason       string
	changedFiles int
	hunks        []string
}

func newFreshnessRoutes(t *testing.T) *freshnessRoutes {
	t.Helper()
	image := stagedGuest(t)
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	f := newComposedProgramFixture(t)
	ctx := t.Context()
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
	folders := scratch.New(t.TempDir())
	folders.BindNames(sessions)
	testutil.FailErr(t, "install namespace", svc.BindDatabases(ctx, folders, f.Boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close database views", svc.CloseDatabases()) })

	life := new(execution.Lifetime)
	life.SetScratch(folders)
	contexts := toolcontext.New(sessions, nil, svc, limits.New(settings.SessionLimits{}, svc), profiles.New(sessions, nil, svc), nil, life)
	contexts.SetProjects(registry)
	f.Configure = func(tc *tools.ToolContext) {
		live, err := contexts.Build(ctx, sess, tc.ProfileID(), inject.Machine{ProfileID: tc.ProfileID()})
		testutil.FailErr(t, "tool context", err)
		tc.Source.Roots = live.Source.Roots
		tc.Source.ActiveRootID = live.Source.ActiveRootID
		tc.Source.ReadOnly = false
		tc.Source.AskMode = false
		tc.Host.Databases = live.Host.Databases
	}

	py, err := portablepython.NewService(ctx, portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open portable python", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable python", py.Close(context.Background())) })
	f.Host.Commands.SetPortablePython(py)
	t.Cleanup(func() { f.Host.Commands.SetPortablePython(nil) })

	offered := []string{"command", "python"}
	plan := toolsurface.Compile(offered, nil)
	programs := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	pyCtx := toolreach.WithRequest(ctx, toolreach.Freeze(offered, plan).WithProgramTable(programs))
	return &freshnessRoutes{
		f:         f,
		ctx:       ctx,
		rootID:    "root",
		seenPlans: map[string]bool{},
		runPy: func(t *testing.T, code string) portablepython.ToolResponse {
			t.Helper()
			raw, err := f.Invoke(t, pyCtx, "python", map[string]any{"code": code})
			testutil.FailErr(t, "python invoke", err)
			var out portablepython.ToolResponse
			testutil.FailErr(t, "decode python response", json.Unmarshal([]byte(raw), &out))
			if out.ExitCode != 0 || !out.CleanCompletion {
				t.Fatalf("unclean python execution: %s", raw)
			}
			return out
		},
	}
}

func (r *freshnessRoutes) runSQL(t *testing.T, sql string) command.ProgramOutcome {
	t.Helper()
	raw, err := r.f.Call(t, r.ctx, `sqlite3 "$db/root.db" "`+sql+`"`)
	if err != nil {
		t.Fatalf("sqlite3 %s: %v (%s)", sql, err, raw)
	}
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode sqlite3 outcome", json.Unmarshal([]byte(raw), &out))
	if out.Status != 0 || out.StopCode != "" || out.Stderr != "" || out.Truncated || out.NativeGaps != 0 {
		t.Fatalf("sqlite3 incomplete or failed for %s: %+v", sql, out)
	}
	return out
}

func liveTargetOracle(t *testing.T, root string, admittedFiles []string, newName string) routeOracle {
	t.Helper()
	files := slices.Clone(admittedFiles)
	slices.Sort(files)
	const target = "Target"
	var calls, hunks []string
	changed := map[string]bool{}
	for _, rel := range files {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		testutil.FailErr(t, "read live oracle "+rel, err)
		src := string(raw)
		for offset := 0; offset < len(src); {
			idx := strings.Index(src[offset:], target)
			if idx < 0 {
				break
			}
			start := offset + idx
			end := start + len(target)
			offset = end
			changed[rel] = true
			hunks = append(hunks, fmt.Sprintf("%s|%d|%d|%q -> %q", rel, start, end, target, newName))
			isCall := end < len(src) && src[end] == '(' && (start < len("func ") || src[start-len("func "):start] != "func ")
			if isCall {
				prefix := src[:start]
				line := strings.Count(prefix, "\n") + 1
				col := start - strings.LastIndex(prefix, "\n")
				calls = append(calls, fmt.Sprintf("%s|%d|%d|%s", rel, line, col, target))
			}
		}
	}
	return routeOracle{files: files, calls: calls, hunks: hunks, changedFiles: len(changed)}
}

func verifyPreviewMatchesOracle(got capturedPreview, want routeOracle) error {
	if got.state != "ready" || got.reason != "" {
		return fmt.Errorf("preview state=%q reason=%q, want ready/empty", got.state, got.reason)
	}
	if got.changedFiles != want.changedFiles {
		return fmt.Errorf("preview changed_files=%d, want %d", got.changedFiles, want.changedFiles)
	}
	if !slices.Equal(got.hunks, want.hunks) {
		return fmt.Errorf("preview hunks=%v, want %v", got.hunks, want.hunks)
	}
	return nil
}

func (r *freshnessRoutes) assertAllRoutesMatch(t *testing.T, step string, admittedFiles []string, newName string) {
	t.Helper()
	oracle := liveTargetOracle(t, r.f.Dir, admittedFiles, newName)

	// 1. Managed sqlite3 command route: paths, site coordinates, and completeness.
	sqlFiles := nonEmptyLines(r.runSQL(t, "SELECT path FROM files ORDER BY path").Stdout)
	sqlCalls := nonEmptyLines(r.runSQL(t, "SELECT path || '|' || line || '|' || col || '|' || callee FROM calls WHERE callee='Target' ORDER BY path, line, col").Stdout)
	sqlUnresolved := strings.TrimSpace(r.runSQL(t, "SELECT count(*) FROM unresolved_calls").Stdout)
	if !slices.Equal(sqlFiles, oracle.files) || !slices.Equal(sqlCalls, oracle.calls) || sqlUnresolved != "0" {
		t.Fatalf("%s sqlite3 mismatch: files=%v (want %v) calls=%v (want %v) unresolved=%s", step, sqlFiles, oracle.files, sqlCalls, oracle.calls, sqlUnresolved)
	}

	// 2. Managed Portable Python sqlite3 guest route (required; never silently skipped).
	pyCode := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    files = [r[0] for r in db.execute("SELECT path FROM files ORDER BY path")]
    calls = [f"{r[0]}|{r[1]}|{r[2]}|{r[3]}" for r in db.execute("SELECT path, line, col, callee FROM calls WHERE callee='Target' ORDER BY path, line, col")]
    unresolved = db.execute("SELECT count(*) FROM unresolved_calls").fetchone()[0]
print("FILES:" + ",".join(files))
print("CALLS:" + ",".join(calls))
print("UNRESOLVED:" + str(unresolved))
`
	pyOut := r.runPy(t, pyCode)
	if pyOut.Workspace.Partial != 0 || pyOut.Workspace.Refused != 0 || pyOut.Workspace.Rows == 0 {
		t.Fatalf("%s python workspace incomplete: %+v", step, pyOut.Workspace)
	}
	wantPy := "FILES:" + strings.Join(oracle.files, ",") + "\nCALLS:" + strings.Join(oracle.calls, ",") + "\nUNRESOLVED:0\n"
	if pyOut.Stdout != wantPy {
		t.Fatalf("%s python mismatch:\ngot:  %q\nwant: %q", step, pyOut.Stdout, wantPy)
	}

	// 3. Edit preview route tied to the exact new plan_id created by this request.
	req := r.runSQL(t, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'"+newName+"' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Target'")
	if req.CompletedEffects == 0 {
		t.Fatalf("%s edit preview request lacked a receipt: %+v", step, req)
	}
	planLines := nonEmptyLines(r.runSQL(t, "SELECT plan_id || '|' || state || '|' || changed_files || '|' || COALESCE(reason,'') FROM catalog.edit_plans").Stdout)
	var created []capturedPreview
	for _, line := range planLines {
		parts := strings.SplitN(line, "|", 4)
		if len(parts) != 4 {
			t.Fatalf("%s malformed edit_plans row %q", step, line)
		}
		if r.seenPlans[parts[0]] {
			continue
		}
		cf, err := strconv.Atoi(parts[2])
		testutil.FailErr(t, step+" parse changed_files", err)
		created = append(created, capturedPreview{planID: parts[0], state: parts[1], changedFiles: cf, reason: parts[3]})
	}
	if len(created) != 1 {
		t.Fatalf("%s expected exactly 1 new edit plan, got %d (%+v)", step, len(created), created)
	}
	preview := created[0]
	r.seenPlans[preview.planID] = true
	preview.hunks = nonEmptyLines(r.runSQL(t, "SELECT path || '|' || start_byte || '|' || end_byte || '|' || preview FROM catalog.edit_hunks WHERE plan_id='"+preview.planID+"' ORDER BY path, start_byte, end_byte").Stdout)
	if err := verifyPreviewMatchesOracle(preview, oracle); err != nil {
		t.Fatalf("%s edit preview mismatch (plan_id=%s): %v", step, preview.planID, err)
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
		baseSrc    = "package src\n\nfunc Target() {}\n"
		useV1      = "package src\n\nfunc Use() { Target() }\n"
		useShifted = "package src\n\n// shifted line\nfunc UseShifted() {\n\tTarget()\n}\n"
		useV2      = "package src\n\nfunc UseTwice() { Target(); Target() }\n"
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
	snap, err := sourcecatalog.Process().Snapshot(ctx, testdbseed.DefaultProjectID, roots)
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

	r.assertAllRoutesMatch(t, "create", []string{"base.go", "usage.go"}, "RenamedCreate")

	// Stable narrow-to-wide access on the same connection/view for both sqlite3 and Python.
	narrowToWideSQL := "SELECT path FROM files WHERE path='base.go';" +
		"SELECT path FROM files WHERE path='absent.go';" +
		"SELECT path FROM files WHERE path='usage.go';" +
		"SELECT path FROM files ORDER BY path;" +
		"SELECT path || '|' || line || '|' || col || '|' || callee FROM calls WHERE callee='Target' ORDER BY path, line, col;"
	ntwOut := r.runSQL(t, narrowToWideSQL)
	wantNTW := "base.go\nusage.go\nbase.go\nusage.go\nusage.go|3|14|Target\n"
	if ntwOut.Stdout != wantNTW {
		t.Fatalf("sqlite3 narrow-to-wide = %q, want %q", ntwOut.Stdout, wantNTW)
	}
	pyNTW := r.runPy(t, `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "root.db") as db:
    a = [r[0] for r in db.execute("SELECT path FROM files WHERE path='base.go'")]
    m = [r[0] for r in db.execute("SELECT path FROM files WHERE path='absent.go'")]
    b = [r[0] for r in db.execute("SELECT path FROM files WHERE path='usage.go'")]
    all_f = [r[0] for r in db.execute("SELECT path FROM files ORDER BY path")]
    calls = [f"{r[0]}|{r[1]}|{r[2]}|{r[3]}" for r in db.execute("SELECT path, line, col, callee FROM calls WHERE callee='Target'")]
print(a, m, b, all_f, calls)
`)
	wantPyNTW := "['base.go'] [] ['usage.go'] ['base.go', 'usage.go'] ['usage.go|3|14|Target']\n"
	if pyNTW.Stdout != wantPyNTW || pyNTW.Workspace.Partial != 0 || pyNTW.Workspace.Refused != 0 {
		t.Fatalf("python narrow-to-wide = %q (%+v), want %q", pyNTW.Stdout, pyNTW.Workspace, wantPyNTW)
	}

	// 2. Same-file shifted replacement with UNCHANGED file and per-path counts.
	write("usage.go", useShifted)
	r.assertAllRoutesMatch(t, "replace_same_count_shifted", []string{"base.go", "usage.go"}, "RenamedShift")

	// 3. External replacement adding a second call site in usage.go.
	write("usage.go", useV2)
	r.assertAllRoutesMatch(t, "replace_two_calls", []string{"base.go", "usage.go"}, "RenamedTwice")

	// 4. External move usage.go -> moved.go.
	testutil.FailErr(t, "rename usage.go", os.Rename(filepath.Join(root, "usage.go"), filepath.Join(root, "moved.go")))
	r.assertAllRoutesMatch(t, "move", []string{"base.go", "moved.go"}, "RenamedMove")

	// 5. External unlink of moved.go must stay complete (status=0, no partial).
	testutil.FailErr(t, "unlink moved.go", os.Remove(filepath.Join(root, "moved.go")))
	r.assertAllRoutesMatch(t, "unlink", []string{"base.go"}, "RenamedUnlink")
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
