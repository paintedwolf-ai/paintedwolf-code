package hitl

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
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

func withPathIdentityInspector(inspector pathIdentityInspector) PathAccessPlanOption {
	return func(cfg *pathAccessPlanConfig) {
		cfg.identityInspector = &inspector
	}
}

func TestCapturePathIdentitiesAndPlanRejectOpenFailureWhenStatSucceeds(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	unopenableParent := filepath.Join(base, "unopenable-parent")
	unopenableExisting := filepath.Join(base, "unopenable-existing")
	validDir := filepath.Join(base, "valid-dir")
	testutil.FailErr(t, "mkdir unopenableParent", os.Mkdir(unopenableParent, 0o700))
	testutil.FailErr(t, "mkdir unopenableExisting", os.Mkdir(unopenableExisting, 0o700))
	testutil.FailErr(t, "mkdir validDir", os.Mkdir(validDir, 0o700))

	// Precondition: Lstat and EntryIdentity succeed on the target directories.
	if _, err := os.Lstat(unopenableParent); err != nil {
		t.Fatalf("precondition Lstat failed: %v", err)
	}
	if _, err := fspath.EntryIdentity(unopenableParent); err != nil {
		t.Fatalf("precondition EntryIdentity failed: %v", err)
	}

	inspector := pathIdentityInspector{
		inspectDir: func(dir string) (string, error) {
			if dir == unopenableParent || dir == unopenableExisting {
				return "", fs.ErrPermission
			}
			return fseffect.InspectApprovedDirectory(dir)
		},
		inspectParent: func(parent string) (string, error) {
			if parent == unopenableParent {
				return "", fs.ErrPermission
			}
			return fseffect.InspectApprovedCreationParent(parent)
		},
	}

	// Missing leaf under unopenable parent must fail up-front before display.
	leafSubj, err := pathgrant.BoundaryRefusalSubject(filepath.Join(unopenableParent, "leaf"), pathgrant.AccessWrite, true)
	testutil.FailErr(t, "BoundaryRefusalSubject leaf", err)
	if _, err := approvedCreationsForSubject(leafSubj, inspector.inspectParent); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("approvedCreationsForSubject err = %v, want permission error", err)
	}
	var pathErr *PathAccessRecoveryError
	if _, err := capturePathIdentities(leafSubj, inspector); !errors.As(err, &pathErr) || pathErr.Reason != PathRecoveryParentInaccessible {
		t.Fatalf("capturePathIdentities(leaf) err = %v, want PathRecoveryParentInaccessible", err)
	}
	if plan, err := PathAccessPlan([]pathgrant.Subject{leafSubj}, ProposedAction{
		Invocation: ActionInvocation{Tool: "write_root"},
		Scope:      ActionScope{SessionID: "s1", RootSessionID: "s1", ProjectID: "p1"},
	}, WithPathAfterRefusal(true), withPathIdentityInspector(inspector)); plan != nil || !errors.As(err, &pathErr) || pathErr.Reason != PathRecoveryParentInaccessible {
		t.Fatalf("PathAccessPlan(leaf) = (%v, %v), want nil + PathRecoveryParentInaccessible", plan, err)
	}

	// Existing directory whose open fails must also fail up-front before display.
	existingSubj, err := pathgrant.BoundaryRefusalSubject(unopenableExisting, pathgrant.AccessWrite, true)
	testutil.FailErr(t, "BoundaryRefusalSubject existing", err)
	if plan, err := PathAccessPlan([]pathgrant.Subject{existingSubj}, ProposedAction{
		Invocation: ActionInvocation{Tool: "write_root"},
		Scope:      ActionScope{SessionID: "s1", RootSessionID: "s1", ProjectID: "p1"},
	}, WithPathAfterRefusal(true), withPathIdentityInspector(inspector)); plan != nil || !errors.As(err, &pathErr) || pathErr.Reason != PathRecoveryTargetInaccessible {
		t.Fatalf("PathAccessPlan(existing) = (%v, %v), want nil + PathRecoveryTargetInaccessible", plan, err)
	}

	// Valid neighbor remains usable and binds its identity.
	validSubj, err := pathgrant.BoundaryRefusalSubject(filepath.Join(validDir, "new-leaf"), pathgrant.AccessWrite, true)
	testutil.FailErr(t, "BoundaryRefusalSubject valid", err)
	validPlan, err := PathAccessPlan([]pathgrant.Subject{validSubj}, ProposedAction{
		Invocation: ActionInvocation{Tool: "write_root"},
		Scope:      ActionScope{SessionID: "s1", RootSessionID: "s1", ProjectID: "p1"},
	}, WithPathAfterRefusal(true), withPathIdentityInspector(inspector))
	testutil.FailErr(t, "PathAccessPlan(valid)", err)
	if validPlan.RecommendedOptionID != "path_access_chat" {
		t.Fatalf("validPlan.RecommendedOptionID = %q, want path_access_chat", validPlan.RecommendedOptionID)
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
