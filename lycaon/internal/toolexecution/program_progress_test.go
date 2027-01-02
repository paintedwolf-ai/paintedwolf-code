package toolexecution

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type fixedMutationProgress struct{ state progress.PrerequisiteState }

func (f fixedMutationProgress) ProgramProgressState(context.Context, string) (progress.PrerequisiteState, error) {
	return f.state, nil
}

func TestReachedMutationProgressUsesResolvedProjectTarget(t *testing.T) {
	invocation, _ := frameFixture(t)
	definition := nativeDefinition(t, "write")
	state := progress.PrerequisiteState{SessionID: invocation.SessionID, RootSessionID: invocation.SessionID, Missing: true}
	provider := fixedMutationProgress{state}
	testutil.FailErr(t, "scratch write", CheckReachedMutationProgress(t.Context(), provider, definition, invocation, "", "/tmp/output"))
	err := CheckReachedMutationProgress(t.Context(), provider, definition, invocation, "r1", "/project/config.json")
	var refusal *toolrejection.ToolReject
	if !errors.As(err, &refusal) || refusal.Code != policycode.ProgressMissing || refusal.Data["path"] != "/project/config.json" {
		t.Fatalf("project write refusal = %v", err)
	}
	provider.state.Missing = false
	provider.state.OpenSteps = 1
	testutil.FailErr(t, "planned project write", CheckReachedMutationProgress(t.Context(), provider, definition, invocation, "r1", "/project/config.json"))
}

func TestOperationProgressUsesMetadataAndExistingExemptions(t *testing.T) {
	invocation, _ := frameFixture(t)
	write := nativeDefinition(t, "write")
	for _, policy := range []toolcontract.ProgressPolicy{toolcontract.ProgressExistingAdmission, toolcontract.ProgressRequired, toolcontract.ProgressNotRequired} {
		facts := write.Facts()
		facts.ProgressGate = policy
		definition, err := toolcontract.NewOperationDefinition(facts)
		testutil.FailErr(t, "freeze progress metadata", err)
		err = CheckOperationProgress(definition, invocation, true, false, false)
		var refusal *toolrejection.ToolReject
		if policy != toolcontract.ProgressNotRequired {
			if !errors.As(err, &refusal) || refusal.Code != policycode.ProgressMissing || refusal.OwnerRef != facts.Contract.Owner || refusal.Data["source_line"] != 1 {
				t.Fatalf("lost actual progress refusal: %v", err)
			}
		} else if err != nil {
			t.Fatalf("ungated operation refused: %v", err)
		}
		for _, exemption := range []struct{ worker, review bool }{{true, false}, {false, true}} {
			testutil.FailErr(t, "existing workflow exemption", CheckOperationProgress(definition, invocation, true, exemption.worker, exemption.review))
		}
		testutil.FailErr(t, "existing valid progress", CheckOperationProgress(definition, invocation, false, false, false))
	}
	testutil.FailErr(t, "read-only operation has no broad command gate", CheckOperationProgress(nativeDefinition(t, "read"), invocation, true, false, false))
	if CheckOperationProgress(toolcontract.OperationDefinition{}, invocation, true, false, false) == nil {
		t.Fatal("missing operation metadata admitted")
	}
}

func TestOperationProgressRejectsCrossSessionState(t *testing.T) {
	invocation, _ := frameFixture(t)
	definition := nativeDefinition(t, "write")
	state := progress.PrerequisiteState{SessionID: invocation.SessionID, RootSessionID: "root-session", OpenSteps: 1}
	testutil.FailErr(t, "matching actual state", CheckOperationProgressState(definition, invocation, state))
	state.SessionID = "foreign-session"
	if CheckOperationProgressState(definition, invocation, state) == nil {
		t.Fatal("foreign progress state admitted")
	}
	state.SessionID, state.RootSessionID = invocation.SessionID, ""
	if CheckOperationProgressState(definition, invocation, state) == nil {
		t.Fatal("missing progress root admitted")
	}
}

func TestReachedProgressGateRefreshesFinishObligationsBeforeMutation(t *testing.T) {
	invocation, _ := frameFixture(t)
	definition := nativeDefinition(t, "write")
	provider := fixedMutationProgress{progress.PrerequisiteState{SessionID: invocation.SessionID, RootSessionID: invocation.SessionID, OpenSteps: 1}}
	testutil.FailErr(t, "admit planned operation", CheckOperationProgressState(definition, invocation, provider.state))
	provider.state.Reconciliation = &progress.Reconciliation{Unaccounted: []progress.UnaccountedResult{{Handle: "fixer#1"}}}
	err := CheckReachedMutationProgress(t.Context(), provider, definition, invocation, "project-root", "/project/result.txt")
	var refused *toolrejection.ToolReject
	if !errors.As(err, &refused) || refused.Code != policycode.ProgressReconciliationRequired {
		t.Fatalf("late finish bypassed write-door refresh: %v", err)
	}
	if refused.OwnerRef != "" || refused.Data["root_session_id"] != provider.state.RootSessionID {
		t.Fatalf("prerequisite category replaced operation resource attribution: %+v", refused)
	}
	for _, name := range []string{"read", "delete"} {
		testutil.FailErr(t, "preserve ungated operation", CheckOperationProgressState(nativeDefinition(t, name), invocation, provider.state))
	}
	provider.state.Reconciliation = nil
	testutil.FailErr(t, "admit acknowledged write", CheckReachedMutationProgress(t.Context(), provider, definition, invocation, "project-root", "/project/result.txt"))
}

// Progress that could not be read admits nothing that depends on it, and holds up
// nothing else.
func TestUnreadProgressStopsOnlyGatedOperations(t *testing.T) {
	invocation, _ := frameFixture(t)
	offline := errors.New("store offline")
	for _, missing := range []bool{false, true} {
		for _, child := range []bool{false, true} {
			state := progress.PrerequisiteState{SessionID: invocation.SessionID, RootSessionID: "root", Missing: missing, WorkerChild: child, Unread: offline}
			for name, gated := range map[string]bool{"write": true, "read": false, "delete": false} {
				err := CheckOperationProgressState(nativeDefinition(t, name), invocation, state)
				if stopped := gated && !child; stopped != errors.Is(err, offline) || !stopped && err != nil {
					t.Errorf("%s: missing=%v worker=%v: %v", name, missing, child, err)
				}
			}
			err := CheckReachedMutationProgress(t.Context(), fixedMutationProgress{state}, nativeDefinition(t, "write"), invocation, "project-root", "/project/a.txt")
			if child == errors.Is(err, offline) || child && err != nil {
				t.Errorf("project write: missing=%v worker=%v: %v", missing, child, err)
			}
		}
	}
}
