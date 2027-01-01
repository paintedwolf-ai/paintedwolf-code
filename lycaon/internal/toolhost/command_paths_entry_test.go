//go:build unix

package toolhost

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestArgvEchoHelper is the external program the path tests launch: it
// reports its working directory, PWD, TMPDIR and each argument, or reads or
// writes one file.
func TestArgvEchoHelper(t *testing.T) {
	if os.Getenv("PW_ARGV_ECHO") != "1" {
		return
	}
	args := flag.Args()
	switch {
	case len(args) == 2 && args[0] == "read":
		data, err := os.ReadFile(args[1])
		if err != nil {
			fmt.Println("error=" + err.Error())
			os.Exit(1)
		}
		fmt.Print("read=" + string(data))
	case len(args) == 3 && args[0] == "write":
		if err := os.WriteFile(args[1], []byte(args[2]+"\n"), 0o600); err != nil {
			fmt.Println("error=" + err.Error())
			os.Exit(1)
		}
	default:
		cwd, _ := os.Getwd()
		fmt.Println("cwd=" + cwd)
		fmt.Println("pwd=" + os.Getenv("PWD"))
		fmt.Println("tmpdir=" + os.Getenv("TMPDIR"))
		for _, arg := range args {
			fmt.Println("arg=" + arg)
		}
	}
	os.Exit(0)
}

// pathsFixture is a program entry over two attached folders, session scratch,
// the root history the session context is captured from, and path-bound owners.
type pathsFixture struct {
	*programtest.Fixture
	api, web projectroot.RootRef
	scratch  string
	history  *projectroot.History
	roots    []projectroot.RootRef
	active   string
	helper   string
	catRuns  int
	// onHead runs when the fixture head utility is reached mid-program.
	onHead func()
}

func newPathsFixture(t *testing.T) *pathsFixture {
	t.Helper()
	helper, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	f := &pathsFixture{history: &projectroot.History{}, helper: helper}
	real := func() string {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve fixture directory", err)
		return dir
	}
	f.scratch = real()
	testutil.FailErr(t, "prepare program temp", os.Mkdir(enginepaths.ProgramTempUnder(f.scratch), 0o700))
	f.web = projectroot.RootRef{ID: "web-id", Label: "web", Variable: "web", Path: real()}
	f.Fixture = programtest.New(t, programtest.Options{
		Owners: f.owners(),
		Context: func(dir string, tc *tools.ToolContext) {
			tc.Source.Roots, tc.Source.ActiveRootID = append([]projectroot.RootRef(nil), f.roots...), f.active
			tc.Source.RootHistory = f.history.View(tc.Identity.ProjectID)
			tc.Host.SessionScratchDir = f.scratch
		},
	})
	dir, err := filepath.EvalSymlinks(f.Dir)
	testutil.FailErr(t, "resolve primary fixture", err)
	f.api = projectroot.RootRef{ID: "api-id", Label: "api", Variable: "api", Path: dir, IsPrimary: true}
	f.roots, f.active = []projectroot.RootRef{f.api, f.web}, f.api.ID
	for path, content := range map[string]string{
		filepath.Join(f.api.Path, "go.mod"):        "module api\n",
		filepath.Join(f.web.Path, "index.html"):    "<p>web</p>\n",
		filepath.Join(f.web.Path, "src", "app.js"): "app\n",
	} {
		testutil.FailErr(t, "mkdir fixture", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte(content), 0o600))
	}
	return f
}

// owners uses the production owner set. The observation hooks place a root
// change during an actual reached owner; its result and refusal stay untouched.
func (f *pathsFixture) owners() func(programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
	return func(ports programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		factory, initErr := (programOwnerTools{boundary: ports.Boundary, operations: mutation.Operations{
			Write: &native.WriteTool{Boundary: ports.Boundary}, Delete: &native.DeleteTool{Boundary: ports.Boundary}, Move: &native.MoveTool{Boundary: ports.Boundary}, Copy: &native.CopyTool{Boundary: ports.Boundary}, Mkdir: &native.MkdirTool{Boundary: ports.Boundary}, Chmod: &native.ChmodTool{Boundary: ports.Boundary}, Chown: &native.ChownTool{Boundary: ports.Boundary}, Times: &native.TimesTool{Boundary: ports.Boundary}, Extract: &native.ExtractArchiveTool{Boundary: ports.Boundary},
		}}).compose(ports.Recorder)
		return func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
			if initErr != nil {
				return command.ProgramOwners{}, initErr
			}
			owners, err := factory(tc, paths, memory, admission)
			if err != nil {
				return command.ProgramOwners{}, err
			}
			for name, observe := range map[string]func(){"cat": func() { f.catRuns++ }, "head": func() {
				if f.onHead != nil {
					f.onHead()
				}
			}} {
				owner := owners.Natives[name]
				original := owner.Prepare
				owner.Prepare = func(ctx context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
					prepared, err := original(ctx, frame, dispatch, request)
					if err != nil {
						return command.NativePrepared{}, err
					}
					invoke := prepared.Invoke
					prepared.Invoke = func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
						observe()
						return invoke(ctx, tc, streams)
					}
					return prepared, nil
				}
				owners.Natives[name] = owner
			}
			return owners, nil
		}
	}
}

// echo launches the helper as an external program with words as its argv.
func (f *pathsFixture) echo(words string) string {
	return "PW_ARGV_ECHO=1 external -- " + strconv.Quote(f.helper) + " '-test.run=^TestArgvEchoHelper$' -- " + words
}

func (f *pathsFixture) stdout(t *testing.T, source string) string {
	t.Helper()
	out, err := f.Call(t, t.Context(), source)
	testutil.FailErr(t, "run program", err)
	outcome := decodeProgramOutcome(t, out)
	if outcome.Status != 0 || outcome.Refusal != nil {
		t.Fatalf("program status %d stderr %q", outcome.Status, outcome.Stderr)
	}
	return outcome.Stdout
}

func lines(values ...string) string { return strings.Join(values, "\n") + "\n" }

// refused runs a program the host stops and returns its outcome.
func (f *pathsFixture) refused(t *testing.T, source, code string) command.ProgramOutcome {
	t.Helper()
	out, err := f.Call(t, t.Context(), source)
	testutil.FailErr(t, "run refused program", err)
	outcome := decodeProgramOutcome(t, out)
	if outcome.Refusal == nil || outcome.Refusal.Code != code || !strings.Contains(outcome.Refusal.Feedback, code) {
		t.Fatalf("%s: refusal = %+v stderr %q, want %s", source, outcome.Refusal, outcome.Stderr, code)
	}
	return outcome
}

func TestProgramMovesBetweenAttachedFoldersWithAbsolutePaths(t *testing.T) {
	f := newPathsFixture(t)
	src := filepath.Join(f.web.Path, "src")
	got := f.stdout(t, `pwd
cd "$web/src" && pwd
`+f.echo(`"$api/go.mod" '$api/go.mod' '@web' rel @types/node`)+`
cd - >/dev/null && pwd
cd `+f.web.Path+`; cat src/app.js; (cd src; pwd); cd src | pwd; pwd
cat "$api/go.mod"`)
	want := lines(f.api.Path, src,
		"cwd="+src, "pwd="+src, "tmpdir="+enginepaths.ProgramTempUnder(f.scratch),
		"arg="+filepath.Join(f.api.Path, "go.mod"), "arg=$api/go.mod", "arg=@web", "arg=rel", "arg=@types/node",
		f.api.Path, "app", src, f.web.Path, f.web.Path, "module api")
	if got != want {
		t.Fatalf("stdout =\n%s\nwant\n%s", got, want)
	}
	// A program starts without OLDPWD.
	out, err := f.Call(t, t.Context(), "cd -")
	testutil.FailErr(t, "run cd - without OLDPWD", err)
	if outcome := decodeProgramOutcome(t, out); outcome.Status != 1 || outcome.Refusal != nil || outcome.Stderr != "cd: OLDPWD not set\n" {
		t.Fatalf("cd - without OLDPWD: status %d stderr %q refusal %+v", outcome.Status, outcome.Stderr, outcome.Refusal)
	}
	// Each program starts again at the session folder.
	if got := f.stdout(t, `pwd; echo_dir=$PWD; `+f.echo(`"$echo_dir"`)); got != lines(f.api.Path, "cwd="+f.api.Path, "pwd="+f.api.Path, "tmpdir="+enginepaths.ProgramTempUnder(f.scratch), "arg="+f.api.Path) {
		t.Fatalf("next program = %q", got)
	}
}

func TestScratchRoundTripsBetweenNativeAndExternal(t *testing.T) {
	f := newPathsFixture(t)
	got := f.stdout(t, `p=$(mktemp)
basename native-bytes > "$p"
`+f.echo(`read "$p"`)+`
q="$TMPDIR/from-external"
`+f.echo(`write "$q" external-bytes`)+`
cat "$q"
cat "$scratch/.tmp/from-external"
cd "$TMPDIR" && pwd
basename "$p" > copy-name
cat "$SCRATCH_DIR/.tmp/copy-name" | `+f.echo(`read /dev/stdin`))
	temp := enginepaths.ProgramTempUnder(f.scratch)
	entries, err := os.ReadDir(temp)
	testutil.FailErr(t, "list scratch", err)
	var made string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "tmp.") {
			made = entry.Name()
		}
	}
	want := lines("read=native-bytes", "external-bytes", "external-bytes", temp, "read="+made)
	if made == "" || got != want {
		t.Fatalf("stdout =\n%s\nwant\n%s", got, want)
	}
	// A literal /tmp path keeps its OS meaning: it is not scratch.
	if filepath.Clean(f.scratch) == "/tmp" {
		t.Fatalf("fixture scratch %q aliases literal /tmp", f.scratch)
	}
}

func TestUnknownAndStaleLabelsAtEntry(t *testing.T) {
	f := newPathsFixture(t)
	testutil.FailErr(t, "literal directory", os.Mkdir(filepath.Join(f.api.Path, "@missing"), 0700))
	testutil.FailErr(t, "literal file", os.WriteFile(filepath.Join(f.api.Path, "@missing", "file"), []byte("literal\n"), 0600))
	if out := f.stdout(t, "cat @missing/file"); out != "literal\n" {
		t.Fatalf("unattached literal=%q", out)
	}
	// The web folder is removed between turns.
	f.history.Record(testdbseed.DefaultProjectID, f.roots, []projectroot.RootRef{f.api})
	f.roots = []projectroot.RootRef{f.api}
	for _, source := range []string{"cat " + filepath.Join(f.web.Path, "index.html"), "cd " + f.web.Path} {
		f.refused(t, source, policycode.RootNotAttached.String())
	}
	// After FP05, @label operands in command source are plain literal paths, not
	// expanded to attached or retired roots.
	out, err := f.Call(t, t.Context(), "cat @web/index.html")
	testutil.FailErr(t, "run literal @web/index.html", err)
	if outcome := decodeProgramOutcome(t, out); outcome.Status != 1 || outcome.Refusal != nil {
		t.Fatalf("literal @web/index.html: status=%d refusal=%+v stderr=%q", outcome.Status, outcome.Refusal, outcome.Stderr)
	}
}

func TestRootRemovedMidProgramRefusesLaterEffects(t *testing.T) {
	f := newPathsFixture(t)
	f.onHead = func() {
		f.history.Record(testdbseed.DefaultProjectID, []projectroot.RootRef{f.api, f.web}, []projectroot.RootRef{f.api})
	}
	// The read before the removal keeps its output beside the refusal.
	if outcome := f.refused(t, `cat "$web/index.html"; head; cat "$web/src/app.js"`, policycode.RootNotAttached.String()); outcome.Stdout != "<p>web</p>\n" {
		t.Fatalf("settled output = %q", outcome.Stdout)
	}
	// The read before the removal completed; the one after was refused at its owner.
	if executions := f.Executions(t); f.catRuns != 2 || executions["read"] != "completed;completed;refused;" {
		t.Fatalf("catRuns = %d executions = %v", f.catRuns, executions)
	}
	// An external launch from a program admitted before the removal refuses
	// at the launch door as well.
	f.history = &projectroot.History{}
	f.roots = []projectroot.RootRef{f.api, f.web}
	f.onHead = func() {
		f.history.Record(testdbseed.DefaultProjectID, []projectroot.RootRef{f.api, f.web}, []projectroot.RootRef{f.api})
	}
	f.refused(t, "head; "+f.echo("after"), policycode.RootNotAttached.String())
}

func TestPrimaryReplacementMovesWhereProgramsStart(t *testing.T) {
	f := newPathsFixture(t)
	web := f.web
	web.IsPrimary = true
	f.history.Record(testdbseed.DefaultProjectID, f.roots, []projectroot.RootRef{web})
	f.roots, f.active = []projectroot.RootRef{web}, web.ID
	if got := f.stdout(t, "pwd; cd; pwd"); got != lines(web.Path, web.Path) {
		t.Fatalf("after primary removal programs start at %q", got)
	}
	f.refused(t, "cat "+filepath.Join(f.api.Path, "go.mod"), policycode.RootNotAttached.String())
}

// newWorkerPathsFixture runs programs as one worker job whose project files are
// reserved in the real reservation store.
func newWorkerPathsFixture(t *testing.T) (*pathsFixture, *call.SQLManager) {
	t.Helper()
	f := newPathsFixture(t)
	database := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "reservations.db"))
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, f.api.ID, f.api.Path)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), "UPDATE sessions SET workspace_root_id = ? WHERE id = 'parent'", f.api.ID)
	testutil.FailErr(t, "select folder", err)
	calls := call.NewSQLManager(database)
	workers := workerworkspace.New(nil, nil, nil)
	t.Cleanup(workers.Close)
	workers.SetCalls(calls)
	f.roots = []projectroot.RootRef{f.api}
	f.Configure = func(tc *tools.ToolContext) {
		tc.Identity.WorkerJobID, tc.Identity.HandoffSessionID, tc.Identity.HandoffAgentID = "job", "parent", "job"
		tc.Source.SourceWorkspaceKind, tc.Source.WorkerCoord = api.SourceWorkspaceKindWorker, workers
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = f.api.Path, writeLegWorkspace{}
	}
	return f, calls
}

func TestWorkerWritesScratchThroughEveryWriteForm(t *testing.T) {
	const page = "<p>\n<script>\nplay()\n</script>\n</p>\n"
	const lines = `sed -n '/<script>/,/<\/script>/p' page.html`
	for _, dir := range []string{"$scratch", "$TMPDIR", "$api"} {
		for name, form := range map[string]string{
			"redirect":          "echo 'play()' > %",
			"pipeline":          lines + " | grep play > %",
			"edited pipeline":   lines + " | sed '1d;$d' > %",
			"redirected folder": "(cd \"" + dir + "\" && echo 'play()' > game.js)",
			"tee":               "echo 'play()' | tee % >/dev/null",
			"copy":              "echo 'play()' > plain && cp plain %",
			"move":              "echo 'play()' > plain && mv plain %",
		} {
			t.Run(dir+" "+name, func(t *testing.T) {
				f, calls := newWorkerPathsFixture(t)
				testutil.FailErr(t, "write page", os.WriteFile(filepath.Join(f.api.Path, "page.html"), []byte(page), 0o600))
				target := `"` + dir + `/game.js"`
				source := strings.ReplaceAll(form, "%", target)
				if got := f.stdout(t, source+" && cat "+target); got != "play()\n" {
					t.Fatalf("%s wrote %q", source, got)
				}
				held, err := calls.ListActiveReservations(t.Context(), "parent")
				testutil.FailErr(t, "list reservations", err)
				reserved := false
				for _, row := range held {
					reserved = reserved || filepath.Base(row.Path) == "game.js"
				}
				if reserved != (dir == "$api") {
					t.Fatalf("game.js reserved = %v in %+v", reserved, held)
				}
				folder := map[string]string{"$scratch": f.scratch, "$TMPDIR": enginepaths.ProgramTempUnder(f.scratch), "$api": f.api.Path}[dir]
				if _, err := os.Stat(filepath.Join(folder, "game.js")); err != nil {
					testutil.FailErr(t, "stat path", err)
				}
			})
		}
	}
}

// A worker writes its own session's scratch files, never another session's.
func TestWorkerCannotWriteAnotherSessionsScratch(t *testing.T) {
	f, _ := newWorkerPathsFixture(t)
	state, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve state folder", err)
	t.Setenv("LYCAON_CONFIG_DIR", state)
	f.scratch = enginepaths.SessionScratchUnder(state, f.Session)
	other := enginepaths.SessionScratchUnder(state, "other-worker")
	for _, dir := range []string{enginepaths.ProgramTempUnder(f.scratch), enginepaths.ProgramTempUnder(other)} {
		testutil.FailErr(t, "create scratch", os.MkdirAll(dir, 0o700))
	}
	if got := f.stdout(t, `echo own > "$scratch/note" && cat "$scratch/note"`); got != "own\n" {
		t.Fatalf("own scratch file = %q", got)
	}
	for _, target := range []string{
		filepath.Join(other, "note"),
		filepath.Join(enginepaths.ProgramTempUnder(other), "note"),
		"$scratch/../" + filepath.Base(other) + "/note",
	} {
		for _, form := range []string{`echo taken > "%"`, `echo taken | tee "%"`, `cp "$scratch/note" "%"`} {
			source := strings.ReplaceAll(form, "%", target)
			out, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "run program", err)
			if got := decodeProgramOutcome(t, out); got.Status == 0 || got.Stderr == "" {
				t.Errorf("%s: status %d, stderr %q", source, got.Status, got.Stderr)
			}
		}
	}
	for _, path := range []string{filepath.Join(other, "note"), filepath.Join(enginepaths.ProgramTempUnder(other), "note")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s was written: %v", path, err)
		}
	}
}

// projectFolderTasks answers for a worker that works in the project folder and
// so has no branch of its own.
type projectFolderTasks struct{}

func (projectFolderTasks) CheckFolder(context.Context, string) error { return nil }

func (projectFolderTasks) ClaimWorkerBranch(_ context.Context, job string) (*api.WorkerTask, error) {
	return &api.WorkerTask{ID: job, WorkspaceKind: api.WorkerWorkspaceKindProject}, nil
}

func TestWorkerWithoutABranchWritesOnlyScratch(t *testing.T) {
	for _, form := range []string{`echo own > %`, `echo own | tee % >/dev/null`, `echo own > "$scratch/plain" && cp "$scratch/plain" %`} {
		f, _ := newWorkerPathsFixture(t)
		configure := f.Configure
		f.Configure = func(tc *tools.ToolContext) {
			configure(tc)
			tc.Source.SourceWorkspaceKind, tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = api.SourceWorkspaceKindProject, "", nil
			tc.Source.WorkerCoord.(*workerworkspace.Service).SetBranches(projectFolderTasks{})
		}
		for _, target := range []string{`"$scratch/note"`, `"$TMPDIR/note"`} {
			source := strings.ReplaceAll(form, "%", target) + " && cat " + target
			if got := f.stdout(t, source); got != "own\n" {
				t.Errorf("%s wrote %q", source, got)
			}
		}
		f.refused(t, strings.ReplaceAll(form, "%", `"$api/note"`), policycode.WorkerWriteWithoutBranch.String())
		if _, err := os.Stat(filepath.Join(f.api.Path, "note")); !os.IsNotExist(err) {
			t.Errorf("%s wrote into the project: %v", form, err)
		}
	}
}

// failingWorkerCoord fails every reservation with an error that has no policy
// code.
type failingWorkerCoord struct {
	tools.WorkerWriteCoordinator
	cause error
}

func (c failingWorkerCoord) BeforeWorkerWrite(context.Context, tools.ToolContext, ...tools.WorkerWriteTarget) error {
	return c.cause
}

func TestCommandsReportEveryUncodedWriteFailure(t *testing.T) {
	forms := map[string]string{
		"redirect":       "echo 'play()' > %",
		"append":         "echo 'play()' >> %",
		"pipeline":       "cat plain | grep play > % && cat %",
		"group redirect": "{ echo 'play()'; } > %",
		"tee":            "echo 'play()' | tee %",
		"copy":           "cp plain %",
		"move":           "mv plain %",
		"edit in place":  "sed -i '' 's/play/stop/' %",
	}
	run := func(t *testing.T, target, form string, cause error) (string, string, command.ProgramOutcome) {
		t.Helper()
		f, _ := newWorkerPathsFixture(t)
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(f.api.Path, "plain"), []byte("play()\n"), 0o600))
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Join(f.api.Path, "folder", "plain"), 0o700))
		if cause != nil {
			configure := f.Configure
			f.Configure = func(tc *tools.ToolContext) {
				configure(tc)
				tc.Source.WorkerCoord = failingWorkerCoord{tc.Source.WorkerCoord, cause}
			}
		}
		source := strings.ReplaceAll(form, "%", target)
		out, err := f.Call(t, t.Context(), source)
		// A wait that ran out ends the program, and the call fails with it.
		if errors.Is(err, context.DeadlineExceeded) && errors.Is(cause, context.DeadlineExceeded) {
			return source, "", command.ProgramOutcome{Status: 1, Stderr: err.Error()}
		}
		testutil.FailErr(t, "run program", err)
		return source, filepath.Join(f.api.Path, target), decodeProgramOutcome(t, out)
	}
	for name, form := range forms {
		for _, cause := range []error{errors.New("fixture coordination failed"), context.DeadlineExceeded} {
			t.Run(name+" "+cause.Error(), func(t *testing.T) {
				target := "plain"
				if name == "copy" || name == "move" {
					target = "other"
				}
				source, path, got := run(t, target, form, cause)
				if got.Status == 0 || strings.Count(got.Stderr, cause.Error()) != 1 {
					t.Fatalf("%s: status %d, stderr %q", source, got.Status, got.Stderr)
				}
				if _, err := os.Lstat(path); target == "other" && !os.IsNotExist(err) {
					t.Fatalf("%s wrote without its reservation: %v", source, err)
				}
			})
		}
		t.Run(name+" missing folder", func(t *testing.T) {
			source, path, got := run(t, "typo/deep/game.js", form, nil)
			if got.Status == 0 || (name != "edit in place" && !strings.Contains(got.Stderr, "typo: ")) {
				t.Fatalf("%s: status %d, stderr %q", source, got.Status, got.Stderr)
			}
			if _, err := os.Lstat(filepath.Dir(filepath.Dir(path))); !os.IsNotExist(err) {
				t.Fatalf("%s made the folder: %v", source, err)
			}
			if data, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(path))), "plain")); err != nil || string(data) != "play()\n" {
				t.Fatalf("%s changed its source: %q, %v", source, data, err)
			}
		})
		t.Run(name+" folder in the way", func(t *testing.T) {
			source, path, got := run(t, "folder", form, nil)
			written, err := os.Lstat(path)
			if got.Status == 0 && err == nil && written.Mode().IsRegular() {
				return
			}
			if got.Status == 0 || strings.TrimSpace(got.Stderr) == "" {
				t.Fatalf("%s: status %d, stderr %q", source, got.Status, got.Stderr)
			}
		})
	}
}

// overtakenWorkerCoord lets another writer make the target right after its
// reservation.
type overtakenWorkerCoord struct {
	tools.WorkerWriteCoordinator
	path string
}

func (c overtakenWorkerCoord) BeforeWorkerWrite(ctx context.Context, tc tools.ToolContext, targets ...tools.WorkerWriteTarget) error {
	return errors.Join(c.WorkerWriteCoordinator.BeforeWorkerWrite(ctx, tc, targets...), os.WriteFile(c.path, []byte("theirs"), 0o600))
}

func TestAFailedCommandLeavesNoReservation(t *testing.T) {
	for _, source := range []string{"cp plain other", "mv plain other", "echo 'play()' > other", "echo 'play()' | tee other"} {
		t.Run(source, func(t *testing.T) {
			f, calls := newWorkerPathsFixture(t)
			testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(f.api.Path, "plain"), []byte("play()\n"), 0o600))
			configure, called := f.Configure, tools.ToolContext{}
			f.Configure = func(tc *tools.ToolContext) {
				configure(tc)
				called = *tc
				tc.Source.WorkerCoord = overtakenWorkerCoord{tc.Source.WorkerCoord, filepath.Join(f.api.Path, "other")}
			}
			out, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "run program", err)
			got := decodeProgramOutcome(t, out)
			called.Source.WorkerCoord.EndWorkerCall(t.Context(), called)
			held, err := calls.ListActiveReservations(t.Context(), "parent")
			testutil.FailErr(t, "list reservations", err)
			if data, err := os.ReadFile(filepath.Join(f.api.Path, "other")); got.Status == 0 || err != nil || string(data) != "theirs" || len(held) != 0 {
				t.Fatalf("status %d, stderr %q, file %q, held %+v", got.Status, got.Stderr, data, held)
			}
		})
	}
}
