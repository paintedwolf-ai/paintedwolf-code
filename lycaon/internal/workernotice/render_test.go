package workernotice_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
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
		if !strings.Contains(out.Message, "This round did not start") {
			t.Fatalf("refusal %q message = %q, want 'This round did not start'", ref, out.Message)
		}
		if out.Title == generic.Title || strings.Contains(out.Title, "could not finish") {
			t.Fatalf("refusal %q title = %q, must not say round could not finish", ref, out.Title)
		}
		if out.SuggestedAction == generic.SuggestedAction || strings.Contains(out.SuggestedAction, "where this round stopped") {
			t.Fatalf("refusal %q suggested_action = %q, must not say where round stopped", ref, out.SuggestedAction)
		}
		if strings.Contains(out.Message, "continuation round refused at claim") {
			t.Fatalf("refusal %q leaked Go error text: %q", ref, out.Message)
		}
	}
}
