package promptloop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDocumentFieldsRequireRunReportBinding(t *testing.T) {
	report := guidance.CoordinatorCompletionReport{
		Headline: "Conclusion", Summary: "Assessment", Limits: []string{"Unchecked"},
		Findings: []guidance.CoordinatorFinding{{Title: "Finding"}},
	}
	for _, binding := range []CompletionReportBinding{{}, {RunID: "plan", Phase: "research"}} {
		meta := completionReportMeta("implement_synthesis", binding, report)
		if meta.Scope == api.CompletionReportScopeRun || meta.Headline != "" || meta.Summary != "" || len(meta.Findings) != 0 || len(meta.Limits) != 0 {
			t.Fatalf("ordinary completion retained document fields: %+v", meta)
		}
	}
	meta := completionReportMeta("implement_synthesis", CompletionReportBinding{RunID: "survey", Phase: "report", PhaseDeliversRunReport: true}, report)
	if meta.Scope != api.CompletionReportScopeRun || meta.Headline == "" || len(meta.Findings) != 1 {
		t.Fatalf("enabled report lost document fields: %+v", meta)
	}
}

func testReportFrame() inject.CoordinatorTurnFrame {
	return inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{RunID: "report-run", CurrentPhase: "report"},
		Runtime:    inject.WorkflowRuntimeSnapshot{ReportDocumentEnabled: true},
	}
}

func TestReviewResultRetainsOfferedPhaseForReplay(t *testing.T) {
	st := &promptLoopTurnState{}
	st.coordinatorFrame.RunContext.RunID = "run"
	st.coordinatorFrame.RunContext.CurrentPhase = "claims"
	original := &api.ToolResult{Tool: "submit_verdict", Feedback: []api.ToolFeedback{{Code: "TOOL_ARGS_INVALID"}}}
	msg := api.Message{ToolResult: original}
	bindReviewResult(&msg, st)
	if msg.WorkflowRunID != "run" || msg.ToolResult.Feedback[0].Details["workflow_phase"] != "claims" {
		t.Fatalf("missing review binding: %+v", msg)
	}
	if original.Feedback[0].Details != nil {
		t.Fatal("binding mutated the invocation's feedback")
	}
}

// The durable row carries the run and phase that offered the call, so repair
// accounting reads them from the transcript rather than the advancing run.
func TestRejectedVerdictPersistsWithOfferedBinding(t *testing.T) {
	var persisted []api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{AppendMessages: func(_ context.Context, _ string, rows ...api.Message) error {
			persisted = append(persisted, rows...)
			return nil
		}},
	})
	st := &promptLoopTurnState{}
	st.coordinatorFrame.RunContext.RunID = "run"
	st.coordinatorFrame.RunContext.CurrentPhase = "claims"
	msg := api.Message{ID: "result", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "submit_verdict", ToolCallID: "call", AssistantMessageID: "response", Outcome: api.ToolResultOutcomeRejected, Feedback: []api.ToolFeedback{{Code: "TOOL_ARGS_INVALID"}}}}
	var last time.Time
	_, err := loop.Batch.persistClassifiedToolOutcome(t.Context(), "session", &api.Session{ID: "session"}, nil, &toolCallOutcome{toolMsg: msg, toolName: "submit_verdict"}, &last, st)
	testutil.FailErr(t, "persist rejected verdict", err)
	for _, row := range persisted {
		if row.ToolResult != nil && row.WorkflowRunID == "run" && row.ToolResult.Feedback[0].Details["workflow_phase"] == "claims" {
			return
		}
	}
	t.Fatalf("persisted rows lost the offered workflow binding: %+v", persisted)
}

// Unread members take precedence and survive document repair.
func TestUnreadReportFenceIsRefusedByName(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	hints := loadCoordinatorTestHintConfig(t)
	content := "## Survey\n\nNo exploitable path.\n\n```json\n" + `{
		"findings": [
			{"id": "c1", "title": "Pin bump", "disposition": "act", "ask": {"do": "Bump it.", "effort": "small"}},
			{"id": "c2", "title": "Auth chain", "disposition": "held", "ask": {"do": "Nothing.", "effort": "small"}}
		],
		"set_asides": [{"scanner": "secrets", "paths": ["**/testdata/**"], "reason": "fixtures"}]
	}` + "\n```"
	read := markdownRead(content, true)
	var noted struct {
		code   string
		unread []jsonshape.Issue
	}
	var kick map[string]any
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	var rendered string
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			CheckRunReportDocument: func(context.Context, string, guidance.CoordinatorCompletionReport) ([]guidance.ReportDocumentIssue, error) {
				t.Fatal("document validation ran on an unreadable fence")
				return nil, nil
			},
			HintConfig: hints,
			RejectFmt:  guidance.NewStaticRejectFormatter(hints),
			EvaluateCloseoutBlock: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
				code := policycode.ReportFenceUnreadable
				if gc.Rejection.RejectObservation != guidance.ReportDocumentObservation(code.String()) {
					t.Fatalf("observation = %q, want the unreadable fence first", gc.Rejection.RejectObservation)
				}
				return &oar.Decision{Code: code, Data: gc.RejectData[code.String()]}, nil
			},
			CloseoutTrackingDeps: CloseoutTrackingDeps{
				NoteCloseoutGroundingReject: func(_ context.Context, _, code, _ string, _ guidance.CloseoutDraft, unread []jsonshape.Issue) (int, string) {
					noted.code, noted.unread = code, unread
					return 1, ""
				},
				RenderRepairKick: func(_ context.Context, reader prompts.Reader, _ string, data map[string]any) (string, error) {
					if _, ok := data["retained_document"]; ok {
						kick = data
					}
					var err error
					rendered, err = engine.RenderRepairKick(t.Context(), reader, "coordinator-report-document", data)
					return rendered, err
				},
			},
		},
		Projection: ProjectionDeps{
			AppendMessages:     func(context.Context, string, ...api.Message) error { return nil },
			AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
			UpdateMessage:      func(context.Context, string, string, api.Message) error { return nil },
		},
	})
	assistant := api.Message{ID: "slot-1", Role: api.MessageRoleAssistant, Content: content}
	st := &promptLoopTurnState{coordinatorFrame: testReportFrame(), draftSlotID: "slot-1", draftSlotAppended: true,
		history: []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Survey it"}, assistant}}
	st.reader = testCoordinatorReader(t, st.offeredToolNames...)
	out, err := loop.Closeout.handleAcceptedCloseoutReport(t.Context(), &api.Session{ID: "s1", WorkspacePath: t.TempDir()}, "s1", "coordinator_security_synthesis", st, st.history, assistant, read)
	testutil.FailErr(t, "refuse the unread fence", err)

	if !out.retry || noted.code != policycode.ReportFenceUnreadable.String() || len(noted.unread) != 2 {
		t.Fatalf("outcome = %+v, noted = %+v; want a document retry that keeps both unread members", out, noted)
	}
	if kick == nil || kick["run_report"] != true || !strings.Contains(kick["offenders_sample"].(string), "`findings[].ask` (2): `ask` is a top-level report field") {
		t.Fatalf("kick data = %v, want the grouped member named on a run report", kick)
	}
	for _, want := range []string{"findings[].ask"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("repair omitted %q: %s", want, rendered)
		}
	}
	var fence guidance.WorkflowRunReportDocument
	testutil.FailErr(t, "decode the retained fence", json.Unmarshal([]byte(kick["retained_document"].(string)), &fence))
	if len(fence.Findings) != 2 || fence.Findings[0].Disposition != "act" || len(fence.SetAsides) != 1 || fence.Ask != nil {
		t.Fatalf("retained fence = %+v, want every field the host read and nothing it did not", fence)
	}
}

func TestUnreadReportFencePrecedesArtifactEmbed(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			CheckRunReportDocument: func(context.Context, string, guidance.CoordinatorCompletionReport) ([]guidance.ReportDocumentIssue, error) {
				t.Fatal("unread document reached semantic validation")
				return nil, nil
			},
		},
	})
	read := markdownRead("![report](90dcba36-946a-46c6-933d-e94207b897ab)\n\n```json\n{\"findings\":[{\"id\":\"c1\",\"title\":\"Question\",\"disposition\":\"act\",\"ask\":{\"do\":\"x\"}}]}\n```", true)
	if len(read.Unread) == 0 {
		t.Fatal("fixture must contain an unread report member")
	}
	observed, err := loop.Closeout.observeCloseoutReport(t.Context(), &api.Session{ID: "session"}, nil, "coordinator_security_synthesis", read, true)
	testutil.FailErr(t, "observe unread fence with embed", err)
	if observed.facts.Rejection.RejectObservation != guidance.ReportDocumentObservation(policycode.ReportFenceUnreadable.String()) {
		t.Fatalf("unread fence was masked by embed: %s", observed.facts.Rejection.RejectObservation)
	}
}
