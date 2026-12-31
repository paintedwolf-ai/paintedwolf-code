package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

type writeLegWorkspace struct{}

func (writeLegWorkspace) ValidateMeta(context.Context) error { return nil }

func (writeLegWorkspace) EnsureParents(context.Context, string) error { return nil }

func newWriteLegProgram(t *testing.T, job string, configure func(*tools.ToolContext)) *programtest.Fixture {
	t.Helper()
	f := newComposedProgramFixture(t)
	base := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		if base != nil {
			base(tc)
		}
		tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, job
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = f.Dir, writeLegWorkspace{}
		if configure != nil {
			configure(tc)
		}
	}
	return f
}

// The production owner composition runs the shell probe a model writes.
func TestACOP02RevParseProbeFallsThroughToPwdOnAWriteLeg(t *testing.T) {
	out := &tools.ToolInvocationOut{}
	f := newWriteLegProgram(t, "job-1", func(tc *tools.ToolContext) { tc.Effects.Out = out })
	outcome := callComposedProgram(t, f, `git rev-parse --show-toplevel 2>/dev/null || pwd`)
	if outcome.Refusal != nil || outcome.Status != 0 || outcome.Stderr != "" {
		t.Fatalf("probe outcome: %+v refusal %+v", outcome, outcome.Refusal)
	}
	want, err := filepath.EvalSymlinks(f.Dir)
	testutil.FailErr(t, "resolve workspace", err)
	got, err := filepath.EvalSymlinks(strings.TrimSpace(outcome.Stdout))
	testutil.FailErr(t, "resolve printed directory", err)
	if got != want {
		t.Fatalf("probe printed %q, want %q", got, want)
	}
	if !out.Facts.HasCode(policycode.GitNoRepositoryOnWriteLeg) {
		t.Fatalf("facts = %+v, want the warning's fact", out.Facts)
	}
}

func TestWorkerBranchPinnedMutationsApplyAcrossCommandAndFormTool(t *testing.T) {
	f := newWriteLegProgram(t, "job-1", nil)
	path := filepath.Join(f.Dir, "main.go")
	testutil.FailErr(t, "seed main.go", os.WriteFile(path, []byte("package main\n\nfunc run() string { return wrap(\"alpha\") }\n"), 0o644))

	outcome := runFormTool(t, f, "code_rewrite", toolreach.CodeRewriteArgv, map[string]any{
		"path": "main.go", "pattern": "wrap($A)", "rewrite": "unwrap($A)",
	})
	if outcome.State != "completed" || outcome.Status != 0 {
		t.Fatalf("code_rewrite outcome = %+v", outcome)
	}
	outcome = callComposedProgram(t, f, `
edit --path main.go --old-string 'unwrap("alpha")' --new-string 'unwrap("beta")' &&
grep -q 'unwrap("beta")' main.go &&
replace-lines --path main.go --start 3 --end 3 --content 'func run() string { return unwrap("gamma") }' &&
grep -q 'unwrap("gamma")' main.go
`)
	if outcome.State != "completed" || outcome.Status != 0 {
		t.Fatalf("edit and replace-lines outcome = %+v", outcome)
	}
	mid, err := os.ReadFile(path)
	testutil.FailErr(t, "read main.go after replace-lines", err)
	if !strings.Contains(string(mid), `unwrap("gamma")`) {
		t.Fatalf("main.go after replace-lines = %q, want unwrap(\"gamma\")", mid)
	}
	outcome = callComposedProgram(t, f, `printf 'package main\n\nfunc run() string { return unwrap("delta") }\n' > main.go`)
	if outcome.State != "completed" || outcome.Status != 0 {
		t.Fatalf("redirect write outcome = %+v", outcome)
	}
	got, err := os.ReadFile(path)
	testutil.FailErr(t, "read main.go", err)
	if !strings.Contains(string(got), `unwrap("delta")`) {
		t.Fatalf("main.go = %q", got)
	}
}

func TestWorkerPathsFollowCommittedEffects(t *testing.T) {
	service := workerworkspace.New(nil, nil, nil)
	t.Cleanup(service.Close)
	service.Touches.BeginJob("worker")
	f := newWriteLegProgram(t, "worker", func(tc *tools.ToolContext) { tc.Source.WorkerCoord = service })
	assertPaths := func(complete bool, want ...string) {
		t.Helper()
		_, known := service.Touches.Lookup("worker")
		paths := service.Touches.Paths("worker")
		if known != complete || !slices.Equal(paths, want) {
			t.Errorf("paths %q, complete %v, want %q, complete %v", paths, known, want, complete)
		}
	}
	run := func(source string) {
		t.Helper()
		got, _ := f.RunToCompletion(t, source)
		if got.Refusal != nil || got.Status != 0 {
			t.Fatalf("%q: %+v, refusal %+v", source, got, got.Refusal)
		}
	}
	miss := func() {
		t.Helper()
		got, _ := f.RunToCompletion(t, "edit --path note.txt --old-string missing --new-string new")
		if got.Refusal == nil || got.Refusal.Code != policycode.EditOldStringNotFound.String() {
			t.Fatalf("edit miss: %+v, refusal %+v", got, got.Refusal)
		}
	}
	testutil.FailErr(t, "seed worker file", os.WriteFile(filepath.Join(f.Dir, "note.txt"), []byte("first\n"), 0o600))
	miss()
	assertPaths(true)
	run("edit --path note.txt --old-string first --new-string second")
	miss()
	assertPaths(true, "note.txt")
	run("printf redirected > output.txt")
	assertPaths(true, "note.txt", "output.txt")
	run("mv output.txt moved.txt")
	assertPaths(true, "moved.txt", "note.txt", "output.txt")

	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: f.Dir, IsPrimary: true}}}}
	f.Configure(&tc)
	door := native.NewPythonMutationDoor(tc, []pythondocuments.HostRootConfig{{ID: "r1", Dir: f.Dir}})
	_, err := door.ApplyFile(t.Context(), pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{RootID: "r1", Namespace: pythonruntime.NamespaceWorkspace, RelPath: "python.txt"},
		BaseRevision: pythondocuments.DocumentRevision{Absent: true},
		Bytes:        []byte("from Python"),
		Mode:         0o600,
		Create:       true,
	})
	testutil.FailErr(t, "publish Python write", err)
	assertPaths(true, "moved.txt", "note.txt", "output.txt", "python.txt")

	for _, name := range []string{"old.txt", "remove.txt", "mode.txt", "source.txt"} {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(f.Dir, name), []byte("data"), 0o600))
	}
	run("chmod 600 source.txt")
	run("mkdir created")
	run("cp source.txt created/copy.txt")
	run("mv old.txt renamed.txt")
	run("rm remove.txt")
	run("chmod 644 mode.txt")
	run("ln -s source.txt link.txt")
	assertPaths(true, "created", "created/copy.txt", "link.txt", "mode.txt", "moved.txt", "note.txt", "old.txt", "output.txt", "python.txt", "remove.txt", "renamed.txt")
}

func TestWorkerProgramKeepsKnownWritesAndReportsGap(t *testing.T) {
	w := newWorkerFolder(t, false)
	service := workerworkspace.New(nil, nil, nil)
	t.Cleanup(service.Close)
	configure := w.program.Configure
	var tc tools.ToolContext
	configure(&tc)
	job := tc.Identity.WorkerJobID
	service.Touches.BeginJob(job)
	w.program.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Source.WorkerCoord = service
	}
	w.run("printf before > before.txt")
	if _, known := service.Touches.Lookup(job); !known || !slices.Equal(service.Touches.Paths(job), []string{"before.txt"}) {
		t.Fatalf("before launch paths %q complete %v", service.Touches.Paths(job), known)
	}
	w.run("external -- /bin/sh -c 'echo started > external.txt'")
	data, err := os.ReadFile(filepath.Join(w.root, "external.txt"))
	testutil.FailErr(t, "read output from worker program", err)
	if string(data) != "started\n" {
		t.Fatalf("external output %q", data)
	}
	w.run("printf later > later.txt")
	if _, known := service.Touches.Lookup(job); known || !slices.Equal(service.Touches.Paths(job), []string{"before.txt", "later.txt"}) {
		t.Fatalf("after launch paths %q complete %v", service.Touches.Paths(job), known)
	}
}
