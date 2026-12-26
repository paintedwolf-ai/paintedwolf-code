package worker_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDropReplacementKeepsProjectShapeAndLandsSibling(t *testing.T) {
	for _, originalDirectory := range []bool{false, true} {
		name := "file to directory"
		if originalDirectory {
			name = "directory to file"
		}
		t.Run(name, func(t *testing.T) {
			project := t.TempDir()
			branch := filepath.Join(project, settingsoverlay.DirName(), "overlays", "replacement")
			write := func(root, text string, directory bool) string {
				t.Helper()
				testutil.FailErr(t, "create root", os.MkdirAll(root, 0o755))
				path := filepath.Join(root, "d")
				if directory {
					testutil.FailErr(t, "create directory", os.Mkdir(path, 0o755))
					path = filepath.Join(path, "child")
				}
				testutil.FailErr(t, "write replacement", os.WriteFile(path, []byte(text), 0o644))
				testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(root, "sibling"), []byte(text), 0o644))
				return path
			}
			original := write(project, "original", originalDirectory)
			write(branch, "worker", !originalDirectory)
			task := &api.WorkerTask{
				ID: "replacement", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "parent",
				WorkspacePath: project, WorkspaceRoot: branch, WorkspaceBaselinePath: workspaceBaselinePath(t, project),
				MergeStatus: api.WorkerMergeStatusPending, Status: api.WorkerStatusComplete,
				AgentType: "implementer", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			}
			testbaseline.RecordBranch(t, "root", project, branch)
			queue := &mergeQueueStub{task: task}
			svc := &worker.MergeService{Queue: queue, Branches: queue, Store: &mergeStoreStub{}, Reject: mergeRejectFmt(t)}
			out, err := svc.PromoteOverlay(t.Context(), task.ParentSessionID, task.ID, api.PromoteOverlayInput{
				Resolutions: []api.WorkerPromoteResolution{{Path: "d", Action: api.WorkerPromoteResolutionActionDrop}},
			})
			testutil.FailErr(t, "drop replacement", err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("landing status = %s", out.Status)
			}
			for path, want := range map[string]string{original: "original", filepath.Join(project, "sibling"): "worker"} {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("landed %s: got %q, %v, want %q", path, got, err, want)
				}
			}
		})
	}
}
