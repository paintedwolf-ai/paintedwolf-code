package toolexecution_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingApproveHITL struct {
	requests []hitl.CheckpointRequest
}

func (m *recordingApproveHITL) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.requests = append(m.requests, req)
	return &hitl.CheckpointResponse{CheckpointID: "cp-1", Status: hitl.DecisionStatusApproved}, nil
}

func (m *recordingApproveHITL) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{CheckpointID: id, Status: hitl.DecisionStatusApproved}, nil
}

func TestPromoteOverlayWithWriteAskRuleAsksOnceShowingSuppliedContent(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "shared.txt")
	testutil.FailErr(t, "seed file", os.WriteFile(target, []byte("before\n"), 0o644))

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create approval store", err)
	testutil.FailErr(t, "add write ask rule", store.AddGlobalRule(settings.ApprovalRule{
		Category: settings.ApprovalCategoryTool,
		Pattern:  settings.ToolClassWrite,
		Effect:   settings.ApprovalEffectAsk,
	}))
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))

	t.Run("supplied content asks once and shows the content", func(t *testing.T) {
		registry := tools.NewDefaultRegistry()
		testutil.FailErr(t, "register promote_overlay", registry.Register("promote_overlay", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
			return "promoted", tc.ReviewFileChanges(ctx, tools.ContentChange(tc, target, []byte("before\n"), true, []byte("coordinator-merged\n")))
		}))
		executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "implement")
		mgr := &recordingApproveHITL{}
		executor.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)

		_, err := executor.Invoke(t.Context(), "promote_overlay", map[string]any{
			"overlay_id": "ov-1",
			"resolutions": []any{
				map[string]any{"path": "shared.txt", "action": "keep_both", "content": "coordinator-merged\n"},
			},
		}, tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:               []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
				ActiveRootID:        "root",
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			},
			Identity: tools.InvocationIdentity{
				ProjectID:  "project",
				SessionID:  "chat",
				ToolCallID: "promote-1",
				Agent:      "implement",
			},
		})
		testutil.FailErr(t, "invoke promote_overlay", err)
		if len(mgr.requests) != 1 {
			t.Fatalf("checkpoint requests = %d, want 1", len(mgr.requests))
		}
		changes := mgr.requests[0].Action.Mutations.FileChanges
		if len(changes) != 1 || changes[0].Before != "before\n" || changes[0].After != "coordinator-merged\n" {
			t.Fatalf("checkpoint FileChanges = %+v, want before/after content shown in the single question", changes)
		}
	})

	t.Run("worker-only promotion still asks once under write ask", func(t *testing.T) {
		registry := tools.NewDefaultRegistry()
		testutil.FailErr(t, "register promote_overlay", registry.Register("promote_overlay", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
			return "promoted", tc.ReviewFileChanges(ctx)
		}))
		executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "implement")
		mgr := &recordingApproveHITL{}
		executor.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)

		_, err := executor.Invoke(t.Context(), "promote_overlay", map[string]any{
			"overlay_id": "ov-2",
		}, tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:               []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
				ActiveRootID:        "root",
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			},
			Identity: tools.InvocationIdentity{
				ProjectID:  "project",
				SessionID:  "chat",
				ToolCallID: "promote-2",
				Agent:      "implement",
			},
		})
		testutil.FailErr(t, "invoke promote_overlay", err)
		if len(mgr.requests) != 1 {
			t.Fatalf("checkpoint requests = %d, want 1", len(mgr.requests))
		}
	})
}
