package review_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkflowReviewRealDomainParityAndWorkerFencing(t *testing.T) {
	mgr, run, _, sqlDB := reviewAssignmentDatabaseFixture(t)
	subject := reviewcoverage.Assignment{
		Facts:     reviewcoverage.Facts{Revision: "sealed"},
		Candidate: api.CoverageReview{Revision: "candidate"},
	}
	for i := range 51 {
		id := string(rune('A' + i))
		subject.Facts.Obligations = append(subject.Facts.Obligations, reviewcoverage.Fact{ID: id})
		subject.Candidate.Assessments = append(subject.Candidate.Assessments, api.CoverageAssessment{ID: id})
	}
	binding := reviewcoverage.Binding{
		ID:      "job-assigned",
		RunID:   run.ID,
		Phase:   run.CurrentPhase,
		Agent:   "auditor",
		Purpose: reviewcoverage.IndependentReview,
		Subject: subject,
	}
	testutil.FailErr(t, "record binding", mgr.Store.Assignments.RecordReviewBinding(t.Context(), run, binding))
	setReviewWorkerTasks(mgr, func(context.Context, string) ([]api.WorkerTask, error) {
		return []api.WorkerTask{
			{ID: "job-assigned", ChildSessionID: "child-assigned", WorkflowRunID: run.ID, WorkflowPhase: run.CurrentPhase},
			{ID: "job-sibling", ChildSessionID: "child-sibling", WorkflowRunID: run.ID, WorkflowPhase: run.CurrentPhase},
		}, nil
	})

	svc := recall.NewService(sqlDB, t.TempDir())
	testutil.FailErr(t, "bind workflow.review", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		WorkflowReview: mgr.Assignments.View,
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))

	coordCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: run.SessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			RecallViewGrants:     map[string]bool{"workflow.review": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}

	// 1. Summary, assignments, and paged subject exact parity.
	var subjectNext *recall.RecordContinuation
	for _, tc := range []struct {
		name   string
		params map[string]any
	}{
		{"summary", map[string]any{"view": "summary"}},
		{"assignments", map[string]any{"view": "assignments"}},
		{"subject p1", map[string]any{"view": "subject", "assignment_id": "job-assigned"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacyRaw, err := mgr.Assignments.View(t.Context(), tc.params, coordCtx)
			testutil.FailErr(t, "legacy "+tc.name, err)
			recRaw, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
				"record": map[string]any{"view": "workflow.review", "params": tc.params},
			}, coordCtx)
			testutil.FailErr(t, "recall "+tc.name, err)
			var legData any
			var recRes recall.Result
			testutil.FailErr(t, "decode legacy", json.Unmarshal([]byte(legacyRaw), &legData))
			testutil.FailErr(t, "decode recall", json.Unmarshal([]byte(recRaw), &recRes))
			if !reflect.DeepEqual(recRes.Record.Data, legData) {
				t.Fatalf("%s parity mismatch:\nrecall=%#v\nlegacy=%#v", tc.name, recRes.Record.Data, legData)
			}
			if tc.name == "subject p1" {
				if recRes.Record.NextRequest == nil {
					t.Fatalf("expected subject next_request for 51 obligations: %+v", recRes.Record)
				}
				subjectNext = recRes.Record.NextRequest
			}
		})
	}

	// 2. Follow subject NextRequest and verify exact parity with legacy cursor.
	nextRaw, err := json.Marshal(subjectNext)
	testutil.FailErr(t, "marshal subject next", err)
	var nextArgs map[string]any
	testutil.FailErr(t, "unmarshal subject next", json.Unmarshal(nextRaw, &nextArgs))
	nextParams := nextArgs["record"].(map[string]any)["params"].(map[string]any)
	legacyP2, err := mgr.Assignments.View(t.Context(), nextParams, coordCtx)
	testutil.FailErr(t, "legacy subject p2", err)
	recP2Raw, err := reg.Run(t.Context(), recall.ToolName, nextArgs, coordCtx)
	testutil.FailErr(t, "recall subject p2", err)
	var legP2Data any
	var recP2 recall.Result
	testutil.FailErr(t, "decode legacy p2", json.Unmarshal([]byte(legacyP2), &legP2Data))
	testutil.FailErr(t, "decode recall p2", json.Unmarshal([]byte(recP2Raw), &recP2))
	if !reflect.DeepEqual(recP2.Record.Data, legP2Data) {
		t.Fatalf("subject p2 mismatch:\nrecall=%#v\nlegacy=%#v", recP2.Record.Data, legP2Data)
	}

	// 3. Worker-to-assignment fencing: assigned worker can read own subject;
	// sibling worker is denied with identical READ_REVIEW_INVALID reject!
	assignedWorkerCtx := coordCtx
	assignedWorkerCtx.Identity.SessionID = "child-assigned"
	assignedWorkerCtx.Identity.ParentSessionID = run.SessionID
	assignedWorkerCtx.Identity.WorkerJobID = "job-assigned"
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "workflow.review", "params": map[string]any{"view": "subject", "assignment_id": "job-assigned"}},
	}, assignedWorkerCtx)
	testutil.FailErr(t, "assigned worker reads own subject", err)

	siblingWorkerCtx := coordCtx
	siblingWorkerCtx.Identity.SessionID = "child-sibling"
	siblingWorkerCtx.Identity.ParentSessionID = run.SessionID
	siblingWorkerCtx.Identity.WorkerJobID = "job-sibling"
	_, legacyDeny := mgr.Assignments.View(t.Context(), map[string]any{"view": "subject", "assignment_id": "job-assigned"}, siblingWorkerCtx)
	_, recallDeny := reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{"view": "workflow.review", "params": map[string]any{"view": "subject", "assignment_id": "job-assigned"}},
	}, siblingWorkerCtx)
	var lRej, rRej *toolrejection.ToolReject
	if !errors.As(legacyDeny, &lRej) || !errors.As(recallDeny, &rRej) || lRej.Code != rRej.Code {
		t.Fatalf("sibling worker fencing mismatch: legacy=%v recall=%v", legacyDeny, recallDeny)
	}

	// 4. Denied workflow.review stays denied via help and guessed assignment_id.
	deniedCtx := coordCtx
	deniedCtx.Turn.TurnOfferedToolNames = []string{"recall"}
	deniedCtx.Turn.RecallViewGrants = nil
	helpOut, err := reg.Run(t.Context(), recall.ToolName, map[string]any{"record": map[string]any{"view": "help"}}, deniedCtx)
	testutil.FailErr(t, "denied help", err)
	if strings.Contains(helpOut, `"workflow.review"`) {
		t.Fatalf("denied workflow.review leaked into help: %s", helpOut)
	}
	_, err = reg.Run(t.Context(), recall.ToolName, nextArgs, deniedCtx)
	if !errors.As(err, &rRej) || rRej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED for denied continuation, got %v", err)
	}
}
