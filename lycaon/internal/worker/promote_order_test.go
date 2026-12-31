package worker_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAssessPromotePaths3WayCleanIfFirstWhenSiblingWouldConflict(t *testing.T) {
	primary := t.TempDir()
	branchA := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-a")
	branchB := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-b")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branchA, 0o755))
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branchB, 0o755))

	body := "a\nb\nc\n"
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(primary, "shared.go"), []byte(body), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branchA, "shared.go"), []byte("a\nA\nc\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branchB, "shared.go"), []byte("a\nB\nc\n"), 0o644))

	baseline := map[string]testbaseline.File{
		"shared.go": {Content: body},
	}
	raw := testbaseline.FromFiles(t, "root", baseline)

	taskA := &api.WorkerTask{
		ID:                    "job-a",
		ParentSessionID:       "sess-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkerFolders:         testbaseline.Folders(t, branchA),
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"shared.go"}},
		WorkspaceBaselinePath: raw,
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", taskA.WorkspacePath, taskA.WorkspaceRoot)
	taskB := *taskA
	taskB.ID = "job-b"
	taskB.WorkspaceRoot = branchB
	testbaseline.RecordBranch(t, "root", taskB.WorkspacePath, taskB.WorkspaceRoot)

	svc := &worker.MergeService{
		Sessions: overlapSessionLister{tasks: []api.WorkerTask{*taskA, taskB}},
	}
	got, err := worker.AssessPromotePaths3Way(context.Background(), svc, worker.ChatResults{SessionID: "sess-1"}, taskA, []string{"shared.go"})
	testutil.FailErr(t, "AssessPromotePaths3Way", err)
	if len(got.Conflicts) != 0 {
		t.Fatalf("conflicts=%v want none", got.Conflicts)
	}
	var order worker.PromotePathOrder
	for _, row := range got.PathOrders {
		if row.Path == "shared.go" {
			order = row
			break
		}
	}
	if order.Order != api.WorkerPromoteOrderCleanIfFirst {
		t.Fatalf("order=%q want clean_if_first", order.Order)
	}
	if len(order.BlockedBy) != 1 || order.BlockedBy[0] != "job-b" {
		t.Fatalf("blocked_by=%v want [job-b]", order.BlockedBy)
	}
	testutil.FailErr(t, "grow sibling", os.WriteFile(filepath.Join(branchB, "shared.go"), []byte(strings.Repeat("x", workspacebaseline.MaxContentBytes+1)), 0o644))
	for _, task := range []*api.WorkerTask{taskA, &taskB} {
		got, err := worker.AssessPromotePaths3Way(t.Context(), svc, worker.ChatResults{SessionID: "sess-1"}, task, []string{"shared.go"})
		testutil.FailErr(t, "assess large sibling", err)
		if len(got.PathOrders) != 1 || got.PathOrders[0].Order != api.WorkerPromoteOrderSequential || len(got.PathOrders[0].PromoteAfter) != 0 || len(got.PathOrders[0].BlockedBy) != 0 {
			t.Fatalf("%s with large sibling got order %+v", task.ID, got.PathOrders)
		}
	}
}

func TestAssessPromotePaths3WayIndependentWhenLineDistant(t *testing.T) {
	primary := t.TempDir()
	branchA := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-a")
	branchB := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-b")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branchA, 0o755))
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branchB, 0o755))

	body := "a\nb\nc\n"
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(primary, "shared.go"), []byte(body), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branchA, "shared.go"), []byte("a\nB\nc\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branchB, "shared.go"), []byte("a\nb\nC\n"), 0o644))

	baseline := map[string]testbaseline.File{
		"shared.go": {Content: body},
	}
	raw := testbaseline.FromFiles(t, "root", baseline)

	taskA := &api.WorkerTask{
		ID:                    "job-a",
		ParentSessionID:       "sess-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkerFolders:         testbaseline.Folders(t, branchA),
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"shared.go"}},
		WorkspaceBaselinePath: raw,
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", taskA.WorkspacePath, taskA.WorkspaceRoot)
	taskB := *taskA
	taskB.ID = "job-b"
	taskB.WorkspaceRoot = branchB
	testbaseline.RecordBranch(t, "root", taskB.WorkspacePath, taskB.WorkspaceRoot)

	svc := &worker.MergeService{
		Sessions: overlapSessionLister{tasks: []api.WorkerTask{*taskA, taskB}},
	}
	got, err := worker.AssessPromotePaths3Way(context.Background(), svc, worker.ChatResults{SessionID: "sess-1"}, taskA, []string{"shared.go"})
	testutil.FailErr(t, "AssessPromotePaths3Way", err)
	for _, row := range got.PathOrders {
		if row.Path == "shared.go" && row.Order == api.WorkerPromoteOrderCleanIfFirst {
			t.Fatalf("line-distant edits should not be clean_if_first: %+v", row)
		}
	}
}

func TestPromotionOrderReadsQualifiedSecondaryRoot(t *testing.T) {
	primary, secondary := t.TempDir(), t.TempDir()
	roots := []projectroot.RootRef{{ID: "primary", Label: "app", Path: primary, IsPrimary: true}, {ID: "secondary", Label: "library", Path: secondary}}
	testutil.FailErr(t, "write current primary", os.WriteFile(filepath.Join(secondary, "shared.txt"), []byte("current\n"), 0600))
	makeTask := func(id, before, after string) api.WorkerTask {
		branch := t.TempDir()
		for _, root := range roots {
			dir, err := projectroot.BranchDirForID(root.ID)
			testutil.FailErr(t, "resolve branch root", err)
			testutil.FailErr(t, "create branch root", os.MkdirAll(filepath.Join(branch, dir), 0700))
		}
		testbaseline.RecordRoots(t, branch, roots)
		dir, err := projectroot.BranchDirForID("secondary")
		testutil.FailErr(t, "resolve edited root", err)
		file := filepath.Join(branch, dir, "shared.txt")
		testutil.FailErr(t, "write baseline", os.WriteFile(file, []byte(before), 0600))
		data := t.TempDir()
		baselines := workspacebaseline.New(nil, sourceblob.New(filepath.Join(data, "source-content")), filepath.Join(data, "baselines"))
		baseline, err := baselines.Capture(t.Context(), id, workspacebaseline.Branch(roots, branch))
		testutil.FailErr(t, "capture baseline", err)
		testutil.FailErr(t, "write branch change", os.WriteFile(file, []byte(after), 0600))
		return api.WorkerTask{ID: id, ParentSessionID: "parent", WorkspaceRootID: "primary", WorkspacePath: primary, WorkerFolders: testbaseline.Folders(t, branch), WorkspaceBaselinePath: baseline, Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"@library/shared.txt"}}}
	}
	task := makeTask("job", "base\n", "worker\n")
	sibling := makeTask("sibling", "current\n", "base\n")
	svc := &worker.MergeService{Sessions: overlapSessionLister{tasks: []api.WorkerTask{task, sibling}}}
	got, err := worker.AssessPromotePaths3Way(t.Context(), svc, worker.ChatResults{SessionID: "parent"}, &task, []string{"@library/shared.txt"})
	testutil.FailErr(t, "assess qualified path", err)
	if len(got.PathOrders) != 1 || got.PathOrders[0].Order != api.WorkerPromoteOrderCleanAfter || len(got.PathOrders[0].PromoteAfter) != 1 || got.PathOrders[0].PromoteAfter[0] != "sibling" {
		t.Fatalf("promotion order = %+v", got.PathOrders)
	}
	for _, id := range []string{"before", "z-after"} {
		other := makeTask(id, "current\n", "other\n")
		svc.Sessions = overlapSessionLister{tasks: []api.WorkerTask{task, sibling, other}}
		got, err := worker.AssessPromotePaths3Way(t.Context(), svc, worker.ChatResults{SessionID: "parent"}, &task, []string{"@library/shared.txt"})
		testutil.FailErr(t, "assess competing siblings", err)
		if len(got.PathOrders) != 1 || got.PathOrders[0].Order != api.WorkerPromoteOrderSequential || len(got.PathOrders[0].PromoteAfter) != 0 || len(got.PathOrders[0].BlockedBy) != 0 {
			t.Errorf("with sibling %q, unproven order = %+v", id, got.PathOrders)
		}
	}
}
