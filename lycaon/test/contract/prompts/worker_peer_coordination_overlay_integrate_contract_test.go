package contract

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/promotefix"
)

// Invalid resolutions leave clean paths untouched.
func TestPromoteAtomicResolutionContractP4(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hints", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rejectFmt := guidance.NewStaticRejectFormatter(cfg)

	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, "lycaon", "sandboxes", "deadbeef", "job-shift")
	contractcheck.FailErr(t, "MkdirAll", os.MkdirAll(branch, 0o755))
	contractcheck.FailErr(t, "WriteFile safe.go", os.WriteFile(filepath.Join(branch, "safe.go"), []byte("safe\n"), 0o644))

	base, primary, branchBody := promotefix.LineShiftBodies()
	contractcheck.FailErr(t, "WriteFile shifted.py branch", os.WriteFile(filepath.Join(branch, "shifted.py"), []byte(branchBody), 0o644))
	contractcheck.FailErr(t, "WriteFile shifted.py primary", os.WriteFile(filepath.Join(dir, "shifted.py"), []byte(primary), 0o644))

	task := &api.WorkerTask{
		ID:              "job-shift",
		ParentSessionID: "parent-1",
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		WorkerFolders:         testbaseline.Folders(t, branch),
		MergeStatus:           api.WorkerMergeStatusPending,
		AgentType:             "implementer",
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"safe.go", "shifted.py"}},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{"shifted.py": {Content: base}}),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", dir, branch)
	svc := &worker.MergeService{
		Queue: contractMergeQueue{task: task}, Branches: contractMergeQueue{task: task},
		Reject:  rejectFmt,
		DataDir: task.WorkspaceStateRoot,
	}
	_, mergeErr := svc.PromoteOverlay(ctx, "parent-1", "job-shift", api.PromoteOverlayInput{
		Detail: "hunks",
		Resolutions: []api.WorkerPromoteResolution{{
			Path: "shifted.py",
			Hunks: []api.WorkerPromoteHunkResolution{{
				StartLine: 1_000_000,
				EndLine:   1_000_000,
				Content:   "invalid\n",
			}},
		}},
	})
	var reject *toolrejection.ToolReject
	if !errors.As(mergeErr, &reject) || reject.Code != policycode.OverlayPromoteResolutionsRequired {
		t.Fatalf("expected resolution rejection, got %v", mergeErr)
	}
	reason, _ := reject.Data["reason"].(string)
	if !strings.Contains(reason, "hunk range 1000000-1000000") {
		t.Fatalf("expected invalid hunk range, got %+v", reject.Data)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "safe.go")); !os.IsNotExist(statErr) {
		t.Fatalf("rejected promote changed safe.go: %v", statErr)
	}
	preview, err := svc.PreviewForSession(ctx, "parent-1", "job-shift", "hunks", []string{"shifted.py"})
	contractcheck.FailErr(t, "preview", err)
	if len(preview.Conflicts) == 0 {
		t.Fatal("preview expected conflicts")
	}
}

type contractMergeQueue struct {
	task *api.WorkerTask
}

func (q contractMergeQueue) Get(jobID string) (*api.WorkerTask, bool) {
	if q.task == nil || q.task.ID != jobID {
		return nil, false
	}
	cp := *q.task
	return &cp, true
}

func (q contractMergeQueue) Lineage(context.Context, string, string) (*resultlineage.Lineage, error) {
	return resultlineage.New([]resultlineage.Result{{JobID: q.task.ID, Status: q.task.MergeStatus}}, nil), nil
}

func (q contractMergeQueue) EnsureWorkerBranch(ctx context.Context, jobID string) (*api.WorkerTask, *worker.BranchLease, worker.BranchEnsureReport, error) {
	task, ok := q.Get(jobID)
	if !ok {
		return nil, nil, worker.BranchEnsureReport{}, worker.ErrWorkerBranchUnavailable
	}
	lease, err := worker.LeaseExistingBranch(ctx, task, worker.BranchLeaseOptions{Touch: true})
	if err != nil {
		return nil, nil, worker.BranchEnsureReport{}, err
	}
	return task, lease, worker.BranchEnsureReport{}, nil
}
