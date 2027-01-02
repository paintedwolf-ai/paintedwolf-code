package workernotice_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workernotice"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func loadWorkerFailureNoticeCatalog(t *testing.T) *usernotice.Catalog {
	t.Helper()
	root := testpath.ModuleRoot()
	cfg, err := usernotice.LoadNoticeDir(filepath.Join(root, "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "usernotice.Load", err)
	return usernotice.NewCatalog(cfg)
}

func TestRenderExecuteFailureModelTimeout(t *testing.T) {
	renderer := workernotice.NewRenderer(loadWorkerFailureNoticeCatalog(t))
	err := errors.Join(promptloop.ErrLLMTurnTimeout, context.DeadlineExceeded)
	out := renderer.RenderExecuteFailure(err)
	if out.Code != "worker_model_timeout" {
		t.Fatalf("Code = %q want worker_model_timeout", out.Code)
	}
	if strings.TrimSpace(out.Title) == "" || strings.TrimSpace(out.Message) == "" {
		t.Fatalf("RenderExecuteFailure = %+v want title and message", out)
	}
}

func TestRenderExecuteFailureOwnerUnsettled(t *testing.T) {
	renderer := workernotice.NewRenderer(loadWorkerFailureNoticeCatalog(t))
	out := renderer.RenderExecuteFailure(promptloop.ErrOwnerUnsettled)
	if out.Code != "worker_owner_unsettled" {
		t.Fatalf("Code = %q want worker_owner_unsettled", out.Code)
	}
	if !strings.Contains(out.Message, "not a workspace-setup") {
		t.Fatalf("Message = %q want subsystem-owner failure copy", out.Message)
	}
}

func TestRenderExecuteFailureWorkspaceUnavailable(t *testing.T) {
	renderer := workernotice.NewRenderer(loadWorkerFailureNoticeCatalog(t))
	out := renderer.RenderExecuteFailure(errors.Join(worker.ErrWorkerBranchClaimFailed, errors.New("setup failed")))
	if out.Code != "worker_workspace_unavailable" {
		t.Fatalf("Code = %q want worker_workspace_unavailable", out.Code)
	}
}

func TestMissingRepositorySuppliesRecoveryLocations(t *testing.T) {
	catalog := loadWorkerFailureNoticeCatalog(t)
	renderer := workernotice.NewRenderer(catalog)
	root := t.TempDir()
	repo := filepath.Join(root, "worker library")
	cause := &workspace.MissingRepositoryError{Folder: root, Repository: repo}
	out := renderer.RenderExecuteFailure(errors.Join(worker.ErrWorkerBranchClaimFailed, cause))
	want := catalog.RenderWire("worker_workspace_unavailable", map[string]any{
		"reason": "missing_repository", "repository": repo, "folder": root,
	})
	generic := renderer.RenderExecuteFailure(worker.ErrWorkerBranchClaimFailed)
	if out.Code != generic.Code || out.Message == generic.Message || out.Message != want.Message || out.SuggestedAction != want.SuggestedAction {
		t.Fatalf("missing repository rendered as %+v, want %+v", out, want)
	}
	if !strings.Contains(out.Message, repo) || !strings.Contains(out.Message, root) {
		t.Fatalf("missing repository notice omitted recovery locations: message=%q repo=%q folder=%q", out.Message, repo, root)
	}
}

func TestRenderExecuteFailureWorkspaceStorageFull(t *testing.T) {
	renderer := workernotice.NewRenderer(loadWorkerFailureNoticeCatalog(t))
	out := renderer.RenderExecuteFailure(errors.Join(worker.ErrWorkerBranchClaimFailed, workspace.ErrWorkspaceStorageExhausted))
	if out.Code != "worker_workspace_disk_full" {
		t.Fatalf("Code = %q want worker_workspace_disk_full", out.Code)
	}
}

func TestRenderExecuteFailureWorkspaceCapacityDetails(t *testing.T) {
	renderer := workernotice.NewRenderer(loadWorkerFailureNoticeCatalog(t))
	err := errors.Join(
		worker.ErrWorkerBranchClaimFailed,
		workspace.ErrWorkspaceStorageExhausted,
		&adapter.WorkspaceCapacityError{Path: "/data", Required: 30 << 30, Available: 12 << 30},
	)
	out := renderer.RenderExecuteFailure(err)
	if !strings.Contains(out.Message, "30.0 GiB") || !strings.Contains(out.Message, "12.0 GiB") {
		t.Fatalf("Message = %q want required and available capacity", out.Message)
	}
}

func TestRenderExecuteFailureNamesTheFolderObjectsAreBorrowedFrom(t *testing.T) {
	renderer := workernotice.NewRenderer(loadWorkerFailureNoticeCatalog(t))
	out := renderer.RenderExecuteFailure(errors.Join(worker.ErrWorkerBranchClaimFailed, &privategit.BorrowedObjectsError{Folder: "/library/objects"}))
	if !strings.Contains(out.Message, "/library/objects") || !strings.Contains(out.SuggestedAction, "/library/objects") {
		t.Fatalf("the folder to attach is not named: %+v", out)
	}
}

func TestRenderExecuteFailureNamesTheFolderOfAWorkerThatCannotBeReadBack(t *testing.T) {
	renderer := workernotice.NewRenderer(loadWorkerFailureNoticeCatalog(t))
	out := renderer.RenderExecuteFailure(fmt.Errorf("publish: %w", &workspace.BranchUnreadableError{Root: "/workers/job", Err: errors.New("damaged")}))
	if out.Code != "worker_workspace_unavailable" || !strings.Contains(out.Message, "/workers/job") {
		t.Fatalf("the folder with the worker's files is not named: %+v", out)
	}
}

func TestRenderExecuteFailureClaimRefusalUsesPackCopyForEveryRefusal(t *testing.T) {
	renderer := workernotice.NewRenderer(loadWorkerFailureNoticeCatalog(t))
	generic := renderer.RenderExecuteFailure(errors.New("generic failure"))
	for _, ref := range api.AllWorkerRoundNextRefusedValues() {
		out := renderer.RenderExecuteFailure(&worker.ClaimRefusalError{Refusal: ref})
		if strings.TrimSpace(out.Message) == "" {
			t.Fatalf("refusal %q rendered empty message", ref)
		}
		if out.Message == generic.Message {
			t.Fatalf("refusal %q fell back to generic message %q", ref, out.Message)
		}
		if strings.TrimSpace(out.Title) == "" || out.Title == generic.Title {
			t.Fatalf("refusal %q title = %q, want non-empty title distinct from generic %q", ref, out.Title, generic.Title)
		}
		if strings.TrimSpace(out.SuggestedAction) == "" || out.SuggestedAction == generic.SuggestedAction {
			t.Fatalf("refusal %q suggested_action = %q, want non-empty action distinct from generic %q", ref, out.SuggestedAction, generic.SuggestedAction)
		}
		if strings.Contains(out.Message, "continuation round refused at claim") {
			t.Fatalf("refusal %q leaked Go error text: %q", ref, out.Message)
		}
	}
}

func TestUnsavedChangesNameOnlyAFolderThatCanBeRead(t *testing.T) {
	renderer := workernotice.NewRenderer(loadWorkerFailureNoticeCatalog(t))
	for _, place := range []workspace.FilesPlace{
		workspace.FilesInFolder, workspace.FilesMounted, workspace.FilesUnmounted, workspace.FilesRecovered, workspace.FilesGone,
	} {
		for _, continues := range []bool{false, true} {
			notice := renderer.RenderExecuteFailure(&worker.UnsavedChangesError{
				Files: workspace.WorkerFiles{Place: place, Folder: "/workers/one"}, Continues: continues,
			})
			named := strings.Contains(notice.Message, "/workers/one")
			if want := place == workspace.FilesInFolder || place == workspace.FilesRecovered || place == workspace.FilesMounted && !continues; named != want {
				t.Fatalf("%s continues=%v names the folder: %v, want %v: %q", place, continues, named, want, notice.Message)
			}
		}
	}
}
