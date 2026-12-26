package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type branchWriteJobs struct {
	job *api.WorkerTask
	err error
}

func (j branchWriteJobs) Get(id string) (*api.WorkerTask, bool) {
	return j.job, j.job != nil && j.job.ID == id
}

func (j branchWriteJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := j.Get(id)
	return task, ok, j.err
}

func TestWorkerCreatesParentsOnlyWhenWriting(t *testing.T) {
	ctx := t.Context()
	roots := []projectroot.RootRef{{ID: "p", Label: "app", Path: t.TempDir(), IsPrimary: true}}
	mgr := workspace.NewManager(filepath.Join(t.TempDir(), "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, _, err := mgr.CreateWorkerWorkspaceFromSources(ctx, roots, roots, "p", "job")
	testutil.FailErr(t, "create branch", err)
	branch, err := newBranchWorkspace(binding.Root)
	testutil.FailErr(t, "new branch workspace", err)
	coord := workerworkspace.New(nil, nil, nil)
	t.Cleanup(coord.Close)
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "job", Agent: "implementer"},
		Source: tools.InvocationSource{
			Roots: roots, ActiveRootID: "p", WorkerBranchRoot: binding.Root,
			BranchWorkspace: branch, WorkerCoord: coord,
		},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID:    "implementer",
		Tools: map[string]bool{"write": true, "command": true},
	}})
	writer := native.WriteTool{Boundary: boundary}
	job := &api.WorkerTask{ID: "job", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
	for _, tcse := range []struct {
		name string
		jobs workerworkspace.Tasks
	}{
		{"failed", branchWriteJobs{job: job, err: context.Canceled}},
		{"missing", branchWriteJobs{}},
		{"readonly", branchWriteJobs{job: &api.WorkerTask{ID: "job", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}}},
	} {
		coord.SetTasks(tcse.jobs)
		if _, err := writer.Run(ctx, map[string]any{"path": tcse.name + "/file", "content": "no"}, tc); err == nil {
			t.Errorf("%s write succeeded", tcse.name)
		}
		if _, err := os.Lstat(filepath.Join(binding.Root, tcse.name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("parent after %s write: %v", tcse.name, err)
		}
	}
	coord.SetTasks(branchWriteJobs{job: job})
	_, err = writer.Run(ctx, map[string]any{"path": " dir/file", "content": "tool"}, tc)
	testutil.FailErr(t, "write new nested file", err)
	args := map[string]any{"command": "true", "stdout_to": filepath.Join(binding.Root, "@types", "file")}
	plan, err := commandsurface.ParsePlan(args)
	testutil.FailErr(t, "parse command", err)
	out, err := command.CommandIO(ctx, boundary, tc, plan, args, "command")
	testutil.FailErr(t, "resolve command redirect", err)
	if _, err := os.Lstat(filepath.Join(binding.Root, "@types")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("redirect created a parent before writing: %v", err)
	}
	testutil.FailErr(t, "publish command redirect", out.Redirect.Commit(ctx, out.Redirect.Stdout.Location, strings.NewReader("command"), false))
	door := native.NewPythonMutationDoor(tc, []pythondocuments.HostRootConfig{{ID: "p", Dir: binding.Root}})
	_, err = door.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "p", RelPath: "python/file"},
		BaseRevision: pythondocuments.DocumentRevision{RootID: "p", Absent: true},
		Bytes:        []byte("python"),
		Create:       true,
	})
	testutil.FailErr(t, "publish Python write", err)
	for dir, want := range map[string]string{" dir": "tool", "@types": "command", "python": "python"} {
		parent := filepath.Join(binding.Root, dir)
		got, err := os.ReadFile(filepath.Join(parent, "file"))
		testutil.FailErr(t, "read nested file", err)
		info, err := os.Stat(parent)
		testutil.FailErr(t, "inspect parent", err)
		if string(got) != want || info.Mode().Perm()&0o007 != 0 {
			t.Errorf("%s wrote %q under parent mode %o", want, got, info.Mode().Perm())
		}
	}
	if _, err := os.Lstat(filepath.Join(binding.Root, "dir")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected trimmed parent: %v", err)
	}
}
