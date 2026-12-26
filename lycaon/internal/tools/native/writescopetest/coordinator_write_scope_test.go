package writescopetest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

type writeJob struct{ task *api.WorkerTask }

func (j writeJob) Get(id string) (*api.WorkerTask, bool) {
	return j.task, j.task.ID == id
}

func (j writeJob) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := j.Get(id)
	return task, found, nil
}

func TestWriteWorkerBranchOutsideProjectTree(t *testing.T) {
	primary := t.TempDir()
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	testutil.FailErr(t, "write primary main", os.WriteFile(filepath.Join(primary, "main.go"), []byte("package main\n"), 0o644))

	branchRoot := enginepaths.JobBranchDir(
		filepath.Join(configDir, enginepaths.WorkerBranchesDirName),
		primary,
		"job-1",
	)
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branchRoot, 0o755))
	testutil.FailErr(t, "write branch main", os.WriteFile(filepath.Join(branchRoot, "main.go"), []byte("package main\n"), 0o644))

	boundary := sandbox.NewBoundary(sandbox.Config{RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID:    "implementer",
		Tools: map[string]bool{"write": true},
	}})

	write := &native.WriteTool{Boundary: boundary}
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Path: primary, IsPrimary: true}},
			ActiveRootID:     "p",
			WorkerBranchRoot: branchRoot,
			BranchWorkspace:  testutil.CompleteBranchWorkspace{}},
		Identity: tools.InvocationIdentity{WorkerJobID: "job-1",
			Agent: "implementer"},
	}
	args := map[string]any{
		"path":    "main.go",
		"content": "// TODO: review here\npackage main\n",
	}
	if _, err := write.Run(t.Context(), args, tctx); err == nil {
		t.Fatal("worker wrote without a coordinator")
	}
	coord := workerworkspace.New(nil, nil, nil)
	t.Cleanup(coord.Close)
	coord.SetTasks(writeJob{task: &api.WorkerTask{ID: "job-1", Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}})
	tctx.Source.WorkerCoord = coord
	out, err := write.Run(t.Context(), args, tctx)
	testutil.FailErr(t, "write under worker branch", err)
	if out == "" {
		t.Fatal("expected write receipt")
	}
	data, err := os.ReadFile(filepath.Join(branchRoot, "main.go"))
	testutil.FailErr(t, "read branch main", err)
	if string(data) != "// TODO: review here\npackage main\n" {
		t.Fatalf("branch main.go = %q", string(data))
	}
}
