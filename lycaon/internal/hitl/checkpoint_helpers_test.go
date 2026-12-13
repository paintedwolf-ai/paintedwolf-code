package hitl

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDecisionSubjectToolApprovalCommand(t *testing.T) {
	got := decisionSubject(storedApprovalCheckpoint(t, ProposedAction{
		Invocation: ActionInvocation{
			Tool: "command",
		},
		Presentation: ActionPresentation{
			Command: "git push origin main",
		},
	}))
	if got != "git push origin main" {
		t.Fatalf("subject = %q", got)
	}
}

func TestDecisionCausingCommandWriteRoot(t *testing.T) {
	task := ApprovalOption{
		ID: "task", Kind: ApprovalOptionLease, Rung: ApprovalRungChat, Scope: ApprovalGrantScopeChat,
		Title: TitleAllowForThisChat, Coverage: "c", ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "r",
		DecisionAction: ApprovalOptionApprove,
		Authority: []ApprovalAuthorityDelta{{
			Kind: AuthorityGrant,
			Grant: &ApprovalGrant{
				ID:            "g1",
				Scope:         ApprovalGrantScopeChat,
				ChatSessionID: "s1",
				Predicate: ApprovalGrantPredicate{
					Category: ApprovalGrantCategoryPath,
					Pattern:  "/Users/me/go",
					Path:     &pathgrant.Path{Path: "/Users/me/go", Access: pathgrant.AccessWrite, Tree: true},
				},
			},
		}},
	}
	plan, err := NewApprovalPlanWithPathSubjects(
		ProposedAction{
			Invocation: ActionInvocation{
				Tool: "write_root",
				Args: map[string]any{"proposed_write_root": "/Users/me/go"},
			},
		},
		ApprovalStagePreSpawn,
		ApprovalSubject{
			Kind: ApprovalSubjectPathAccess, Title: "Write outside the project",
			Targets: []ApprovalTarget{{Kind: "path", Label: "/Users/me/go"}},
		},
		ApprovalPresentation{
			Action: "Write outside the project", Tool: "command", Command: "go mod tidy", Impact: "writes",
			Gate:  api.GateOutsideRootsWrite,
			Cited: []PresentedFact{{Gate: api.GateOutsideRootsWrite, Key: "file.path", Value: "/Users/me/go", Source: "boundary"}},
		},
		[]api.ApprovalGate{api.GateOutsideRootsWrite},
		[]ApprovalOption{task},
		[]ApprovalPathSubject{{Path: "/Users/me/go", Access: pathgrant.AccessWrite, Folder: true}},
		FaceContext{})
	testutil.FailErr(t, "create approval plan", err)
	stored, err := storeApprovalPlan(plan)
	testutil.FailErr(t, "store approval plan", err)
	retained, err := approvalPlanFromMap(stored)
	testutil.FailErr(t, "read retained approval plan", err)
	if retained.ID != plan.ID || len(retained.PathSubjects) != 1 {
		t.Fatalf("retained identity or authority changed: %#v", retained)
	}
	retainedID, err := retained.canonicalID()
	testutil.FailErr(t, "check retained approval identity", err)
	if retainedID != plan.ID {
		t.Fatalf("historical canonical identity = %q, want %q", retainedID, plan.ID)
	}
	row := StoredCheckpoint{
		Kind:     api.CheckpointKindToolApproval,
		ToolName: "write_root",
		Payload:  map[string]any{"approval_plan": stored},
	}
	if got := decisionCausingCommand(row); got != "go mod tidy" {
		t.Fatalf("causing = %q", got)
	}
	if got := decisionTool(row); got != "command" {
		t.Fatalf("tool = %q", got)
	}
	if got := decisionSubject(row); got != "/Users/me/go" {
		t.Fatalf("subject = %q", got)
	}
}

func TestDecisionCausingCommandSuppressedWhenSubjectIsArgv(t *testing.T) {
	got := decisionCausingCommand(storedApprovalCheckpoint(t, ProposedAction{
		Invocation: ActionInvocation{
			Tool: "command",
		},
		Presentation: ActionPresentation{
			Command: "git status",
		},
	}))
	if got != "" {
		t.Fatalf("causing = %q want empty", got)
	}
}

func TestDecisionSubjectContentApplyPath(t *testing.T) {
	got := decisionSubject(StoredCheckpoint{
		Kind: api.CheckpointKindContentApply,
		Path: "src/app.ts",
	})
	if got != "src/app.ts" {
		t.Fatalf("subject = %q", got)
	}
}

func TestDecisionSubjectWritePathArg(t *testing.T) {
	got := decisionSubject(storedApprovalCheckpoint(t, ProposedAction{
		Invocation: ActionInvocation{
			Tool:  "write",
			Files: []string{"README.md"},
		},
	}))
	if got != "README.md" {
		t.Fatalf("subject = %q", got)
	}
}

func TestApprovalPlanIdentityRejectsPersistedContentMutation(t *testing.T) {
	row := storedApprovalCheckpoint(t, ProposedAction{
		Invocation: ActionInvocation{
			Tool: "command",
		},
		Presentation: ActionPresentation{
			Command: "safe command",
		},
	})
	raw := row.Payload["approval_plan"].(map[string]any)
	subject := raw["subject"].(map[string]any)
	targets := subject["targets"].([]any)
	targets[0].(map[string]any)["label"] = "different command"
	if _, err := approvalPlanFromMap(raw); err == nil {
		t.Fatal("mutated persisted plan must fail identity validation")
	}
}

func TestApprovalPlanFromMapPathSubjectsStrictStructureAndLiveDrift(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	ancestor := filepath.Join(base, "ancestor")
	leaf := filepath.Join(ancestor, "leaf")
	testutil.FailErr(t, "mkdir leaf", os.MkdirAll(leaf, 0o700))

	subj, err := pathgrant.BoundaryRefusalSubject(leaf, pathgrant.AccessWrite, true)
	testutil.FailErr(t, "BoundaryRefusalSubject", err)
	plan, err := PathAccessPlan([]pathgrant.Subject{subj}, ProposedAction{
		Invocation: ActionInvocation{Tool: "write_root"},
		Scope:      ActionScope{SessionID: "s1", RootSessionID: "s1", ProjectID: "p1"},
	})
	testutil.FailErr(t, "PathAccessPlan", err)
	stored, err := storeApprovalPlan(plan)
	testutil.FailErr(t, "storeApprovalPlan", err)

	// Post-offer inaccessible ancestor must not fail stored plan reload.
	testutil.FailErr(t, "chmod 0000 ancestor", os.Chmod(ancestor, 0o000))
	t.Cleanup(func() { _ = os.Chmod(ancestor, 0o700) })
	if _, err := approvalPlanFromMap(stored); err != nil {
		t.Fatalf("approvalPlanFromMap failed after ancestor became inaccessible: %v", err)
	}

	// Structurally non-canonical stored path must still be rejected.
	bad := stored["path_subjects"].([]any)[0].(map[string]any)
	bad["path"] = ancestor + "/./leaf"
	if _, err := approvalPlanFromMap(stored); err == nil {
		t.Fatal("approvalPlanFromMap accepted structurally non-canonical path subject")
	}
}

func storedApprovalCheckpoint(t *testing.T, action ProposedAction) StoredCheckpoint {
	t.Helper()
	_, decision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn, Ran: gate.ProducerApprovalRequest,
		ApprovalRequest: &gate.ApprovalRequest{Count: 1},
	}, gate.DefaultPosture)
	plan, err := CompileCheckpointApprovalPlan(CheckpointRequest{
		Title: "Approval needed", ProposedAction: &action, Decision: decision,
	})
	if err != nil {
		t.Fatalf("compile approval plan: %v", err)
	}
	stored, err := storeApprovalPlan(plan)
	if err != nil {
		t.Fatalf("store approval plan: %v", err)
	}
	return StoredCheckpoint{Kind: api.CheckpointKindToolApproval, Payload: map[string]any{"approval_plan": stored}}
}
