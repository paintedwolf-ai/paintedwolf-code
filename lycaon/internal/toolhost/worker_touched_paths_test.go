package toolhost

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerPathsFollowCommittedEffects(t *testing.T) {
	f := newComposedProgramFixture(t)
	service := workerworkspace.New(nil, nil, nil)
	t.Cleanup(service.Close)
	service.Touches.BeginJob("worker")
	f.Configure = func(tc *tools.ToolContext) {
		tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, "worker"
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = f.Dir, writeLegWorkspace{}
		tc.Source.WorkerCoord = service
	}
	assertPaths := func(complete bool, want ...string) {
		t.Helper()
		paths, known := service.Touches.Lookup("worker")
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

	run("external -- /bin/sh -c 'echo started > external.txt'")
	data, err := os.ReadFile(filepath.Join(f.Dir, "external.txt"))
	testutil.FailErr(t, "read output from worker program", err)
	if string(data) != "started\n" {
		t.Fatalf("external output %q", data)
	}
	assertPaths(false, "moved.txt", "note.txt", "output.txt", "python.txt")
	run("printf later > later.txt")
	assertPaths(false, "later.txt", "moved.txt", "note.txt", "output.txt", "python.txt")
}
