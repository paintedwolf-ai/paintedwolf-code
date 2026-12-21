package session_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func workerSummaryFixture(jobID, childSessionID, agentType string, status api.WorkerSummaryStatus) *api.WorkerSummaryMeta {
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:          jobID,
		ChildSessionID: childSessionID,
		AgentType:      agentType,
		State:          string(status),
	})
	return &api.WorkerSummaryMeta{
		WorkerID:       jobID,
		ChildSessionID: childSessionID,
		AgentType:      agentType,
		Status:         status,
		Envelope:       envelope,
	}
}

func TestEnsureWorkerCardProjectionMintsEnqueuePair(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	jobID := "550e8400-e29b-41d4-a716-446655440000"
	if err := mgr.Workers.Cards.Ensure(ctx, parent.ID, workerresults.WorkerDispatchRowInput{
		JobID:      jobID,
		AgentType:  "path-explorer",
		Brief:      "Map how the affected area is implemented today",
		ToolCallID: workerresults.HostTaskCallPrefix + "leg-1",
	}); err != nil {
		testutil.FailErr(t, "EnsureWorkerCardProjection", err)
	}
	if err := mgr.Workers.Cards.Ensure(ctx, parent.ID, workerresults.WorkerDispatchRowInput{
		JobID:      jobID,
		AgentType:  "path-explorer",
		Brief:      "Map how the affected area is implemented today",
		ToolCallID: workerresults.HostTaskCallPrefix + "leg-1",
	}); err != nil {
		testutil.FailErr(t, "EnsureWorkerCardProjection retry", err)
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	if len(msgs) != 2 {
		t.Fatalf("msgs = %d want one assistant/tool pair", len(msgs))
	}
	if msgs[0].Role != api.MessageRoleAssistant || len(msgs[0].ToolCalls) != 1 || msgs[0].ToolCalls[0].Name != "task" {
		t.Fatalf("assistant = %+v want task call", msgs[0])
	}
	if msgs[1].Role != api.MessageRoleTool || msgs[1].ToolResult == nil ||
		msgs[1].ToolResult.Dispatch == nil || msgs[1].ToolResult.Dispatch.WorkerID != jobID {
		t.Fatalf("tool = %+v want job_id binding", msgs[1])
	}
	if got, _ := msgs[1].ToolResult.ToolArgs["agent_type"].(string); got != "path-explorer" {
		t.Fatalf("tool_args.agent_type = %q", got)
	}
	if !strings.Contains(msgs[1].Content, `"status":"enqueued"`) {
		t.Fatalf("content = %q want enqueue JSON", msgs[1].Content)
	}
	if msgs[1].ToolResult.UiVisibility != api.ToolResultUiVisibilityNormal {
		t.Fatalf("ui_visibility = %q want normal", msgs[1].ToolResult.UiVisibility)
	}
}

func TestEnsureWorkerCardProjectionAppendsMissingToolRowForOwningCall(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	if err := store.Transcript.AppendMessages(ctx, parent.ID, api.Message{
		ID:     "a1",
		Role:   api.MessageRoleAssistant,
		Origin: api.MessageOriginModel,
		ToolCalls: []api.ToolCall{{
			ID:   "tc-delegate",
			Name: "delegate_dispatch",
			Args: map[string]any{"leg_id": "leg-1"},
		}},
	}); err != nil {
		testutil.FailErr(t, "AppendMessages", err)
	}
	if err := mgr.Workers.Cards.Ensure(ctx, parent.ID, workerresults.WorkerDispatchRowInput{
		JobID:      "550e8400-e29b-41d4-a716-446655440000",
		AgentType:  "path-explorer",
		ToolCallID: "tc-delegate",
	}); err != nil {
		testutil.FailErr(t, "EnsureWorkerCardProjection", err)
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	if len(msgs) != 2 {
		t.Fatalf("msgs = %d want owning assistant call plus appended tool row", len(msgs))
	}
	if msgs[0].ID != "a1" || msgs[1].Role != api.MessageRoleTool || msgs[1].ToolResult == nil {
		t.Fatalf("unexpected messages: %+v", msgs)
	}
	if msgs[1].ToolResult.AssistantMessageID != "a1" || msgs[1].ToolResult.ToolCallID != "tc-delegate" || msgs[1].ToolResult.Tool != "delegate_dispatch" {
		t.Fatalf("appended tool row not bound to owning call: %+v", msgs[1].ToolResult)
	}
}

func TestCoordinatorDelegateDispatchOneCardThroughPatch(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	jobID := "550e8400-e29b-41d4-a716-446655440000"
	if err := store.Transcript.AppendMessages(ctx, parent.ID, api.Message{
		ID:     "a1",
		Role:   api.MessageRoleAssistant,
		Origin: api.MessageOriginModel,
		ToolCalls: []api.ToolCall{{
			ID:   "tc-delegate",
			Name: "delegate_dispatch",
			Args: map[string]any{"leg_id": "leg-1"},
		}},
	}); err != nil {
		testutil.FailErr(t, "AppendMessages assistant", err)
	}
	enqueueJSON := `{"delegation_id":"dep-1","leg_id":"leg-1","worker_id":"` + jobID + `","status":"enqueued"}`
	tr := guidance.ComposeToolResult(enqueueJSON, guidance.ToolResultFacts{}, nil)
	guidance.ApplyTaskDispatchMetadata("delegate_dispatch", tr, &api.WorkerDispatch{WorkerID: jobID, DelegationID: "dep-1", LegID: "leg-1"})
	tr.ToolCallID = "tc-delegate"
	tr.AssistantMessageID = "a1"
	if err := store.Transcript.AppendMessages(ctx, parent.ID, api.Message{
		ID:         "t1",
		Role:       api.MessageRoleTool,
		Origin:     api.MessageOriginTool,
		Content:    enqueueJSON,
		ToolResult: tr,
	}); err != nil {
		testutil.FailErr(t, "AppendMessages tool", err)
	}
	if err := mgr.Workers.Cards.Ensure(ctx, parent.ID, workerresults.WorkerDispatchRowInput{
		JobID:      jobID,
		AgentType:  "path-explorer",
		ToolCallID: "tc-delegate",
	}); err != nil {
		testutil.FailErr(t, "EnsureWorkerCardProjection", err)
	}
	testdbseed.InsertWorkerJob(t, store.DB(), jobID, "child-1")
	if err := mgr.Workers.Cards.Project(ctx, parent.ID, jobID,
		workerSummaryFixture(jobID, "child-1", "path-explorer", api.WorkerSummaryStatusComplete)); err != nil {
		testutil.FailErr(t, "ProjectWorkerCard", err)
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	cards := 0
	summaries := 0
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleTool && msg.ToolResult != nil {
			cards++
			if msg.ToolResult.Tool != "delegate_dispatch" {
				t.Fatalf("tool = %q want delegate_dispatch", msg.ToolResult.Tool)
			}
			if msg.ToolResult.Dispatch == nil || msg.ToolResult.Dispatch.WorkerID != jobID {
				t.Fatalf("dispatch = %+v", msg.ToolResult.Dispatch)
			}
			if msg.Content != enqueueJSON || msg.WorkerSummary != nil {
				t.Fatalf("dispatch tool card mutated: %+v", msg)
			}
		}
		if msg.Role == api.MessageRoleUser && msg.Origin == api.MessageOriginHost && msg.WorkerSummary != nil {
			summaries++
			if !strings.Contains(msg.Content, "<task ") {
				t.Fatalf("content = %q want the completion envelope as the model-facing body", msg.Content)
			}
			if !strings.Contains(msg.WorkerSummary.Envelope, "<task ") {
				t.Fatalf("worker_summary.envelope = %v", msg.WorkerSummary)
			}
		}
	}
	if cards != 1 || summaries != 1 {
		t.Fatalf("tool cards = %d summaries = %d want 1 each", cards, summaries)
	}
	page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, parent.ID, api.TranscriptPageQuery{Limit: 10})
	testutil.FailErr(t, "GetTranscriptPage", err)
	var projected *api.WorkerSummaryMeta
	for _, msg := range page.Messages {
		if msg.ID == "t1" {
			projected = msg.WorkerSummary
		}
	}
	if projected == nil || !strings.Contains(projected.Envelope, "<task ") {
		t.Fatalf("projected t1 summary = %+v want completion envelope", projected)
	}
}

func TestAppendWorkerSummaryWiresJobIDOnMeta(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child session", err)
	jobID := "550e8400-e29b-41d4-a716-446655440000"
	testdbseed.InsertWorkerJob(t, store.DB(), jobID, child.ID)
	if _, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		Status:         string(api.WorkerSummaryStatusComplete),
		Summary:        "done",
		JobID:          jobID,
		ChildSessionID: child.ID,
		AgentType:      "implementer",
	}); err != nil {
		testutil.FailErr(t, "AppendWorkerSummary", err)
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	// Recovery without dispatch history mints the enqueue-shaped task pair, then appends the host summary.
	if len(msgs) != 3 || msgs[1].Role != api.MessageRoleTool || msgs[1].WorkerSummary != nil ||
		msgs[2].Role != api.MessageRoleUser || msgs[2].Origin != api.MessageOriginHost || msgs[2].WorkerSummary == nil {
		t.Fatalf("msgs = %+v want task call/tool dispatch + host worker_summary", msgs)
	}
	if msgs[2].WorkerSummary.WorkerID != jobID {
		t.Fatalf("worker_summary.job_id = %q want %q", msgs[2].WorkerSummary.WorkerID, jobID)
	}
	if msgs[1].ToolResult == nil || msgs[1].ToolResult.Dispatch == nil || msgs[1].ToolResult.Dispatch.WorkerID != jobID {
		t.Fatalf("tool_result.dispatch = %+v want job %q", msgs[1].ToolResult.Dispatch, jobID)
	}
	if !strings.Contains(msgs[2].Content, "<task ") {
		t.Fatalf("content = %q want the completion envelope as the model-facing body", msgs[2].Content)
	}
	if strings.Contains(msgs[2].Content, `"status":"enqueued"`) {
		t.Fatalf("content = %q still carries the enqueue placeholder", msgs[2].Content)
	}
	if !strings.Contains(msgs[2].WorkerSummary.Envelope, "<task ") {
		t.Fatalf("worker_summary.envelope = %q want completion envelope", msgs[2].WorkerSummary.Envelope)
	}
}

func TestProjectWorkerCardPreservesDispatchJobID(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	jobID := "550e8400-e29b-41d4-a716-446655440000"
	enqueueJSON := `{"agent_type":"implementer","job_id":"` + jobID + `","status":"enqueued"}`
	tr := guidance.ComposeToolResult(enqueueJSON, guidance.ToolResultFacts{}, nil)
	guidance.ApplyTaskDispatchMetadata("task", tr, &api.WorkerDispatch{WorkerID: jobID, AgentType: "implementer"})
	toolMsg := api.Message{
		ID:         "tool-1",
		Role:       api.MessageRoleTool,
		Content:    enqueueJSON,
		ToolResult: tr,
	}
	if err := store.Transcript.AppendMessages(ctx, parent.ID, toolMsg); err != nil {
		testutil.FailErr(t, "AppendMessages", err)
	}
	testdbseed.InsertWorkerJob(t, store.DB(), jobID, "child-1")
	if err := mgr.Workers.Cards.Project(ctx, parent.ID, jobID,
		workerSummaryFixture(jobID, "child-1", "implementer", api.WorkerSummaryStatusComplete)); err != nil {
		testutil.FailErr(t, "ProjectWorkerCard", err)
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	if len(msgs) != 2 || msgs[0].ToolResult == nil || msgs[0].WorkerSummary != nil ||
		msgs[1].Role != api.MessageRoleUser || msgs[1].Origin != api.MessageOriginHost || msgs[1].WorkerSummary == nil {
		t.Fatalf("msgs = %+v", msgs)
	}
	if msgs[0].ToolResult.Dispatch == nil || msgs[0].ToolResult.Dispatch.WorkerID != jobID {
		t.Fatalf("tool_result.dispatch = %+v want job %q", msgs[0].ToolResult.Dispatch, jobID)
	}
	if msgs[0].Content != enqueueJSON {
		t.Fatalf("dispatch content mutated: %q", msgs[0].Content)
	}
	if !strings.Contains(msgs[1].Content, "<task ") {
		t.Fatalf("content = %q want the completion envelope as the model-facing body", msgs[1].Content)
	}
	if !strings.Contains(msgs[1].WorkerSummary.Envelope, "<task ") {
		t.Fatalf("worker_summary.envelope = %v want completion envelope", msgs[1].WorkerSummary)
	}
}

func TestProjectWorkerCardRejectsInvalidSummaryContract(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	jobID := "550e8400-e29b-41d4-a716-446655440000"

	if err := mgr.Workers.Cards.Project(ctx, parent.ID, jobID, nil); err == nil {
		t.Fatal("nil worker summary accepted")
	}

	missingIdentity := workerSummaryFixture(jobID, "child-1", "implementer", api.WorkerSummaryStatusComplete)
	missingIdentity.ChildSessionID = ""
	if err := mgr.Workers.Cards.Project(ctx, parent.ID, jobID, missingIdentity); err == nil {
		t.Fatal("missing child_session_id accepted")
	}

	mismatchedEnvelope := workerSummaryFixture(jobID, "child-1", "implementer", api.WorkerSummaryStatusComplete)
	mismatchedEnvelope.AgentType = "reviewer"
	if err := mgr.Workers.Cards.Project(ctx, parent.ID, jobID, mismatchedEnvelope); err == nil {
		t.Fatal("mismatched envelope identity accepted")
	}
}

func TestProjectWorkerCardAfterDecisionResume(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	jobID := "550e8400-e29b-41d4-a716-446655440001"
	enqueueJSON := `{"agent_type":"implementer","job_id":"` + jobID + `","status":"enqueued"}`
	tr := guidance.ComposeToolResult(enqueueJSON, guidance.ToolResultFacts{}, nil)
	guidance.ApplyTaskDispatchMetadata("task", tr, &api.WorkerDispatch{WorkerID: jobID, AgentType: "implementer"})
	if err := store.Transcript.AppendMessages(ctx, parent.ID, api.Message{
		ID:         "task-row",
		Role:       api.MessageRoleTool,
		Content:    enqueueJSON,
		ToolResult: tr,
	}); err != nil {
		testutil.FailErr(t, "AppendMessages task", err)
	}

	decisionJSON := `{"status":"resumed","job_id":"` + jobID + `","option":"fix tests"}`
	if err := store.Transcript.AppendMessages(ctx, parent.ID, api.Message{
		ID:         "decision-row",
		Role:       api.MessageRoleTool,
		Content:    decisionJSON,
		ToolResult: &api.ToolResult{Tool: "answer_decision", Content: decisionJSON},
	}); err != nil {
		testutil.FailErr(t, "AppendMessages answer_decision", err)
	}

	testdbseed.InsertWorkerJob(t, store.DB(), jobID, "child-1")
	if err := mgr.Workers.Cards.Project(ctx, parent.ID, jobID,
		workerSummaryFixture(jobID, "child-1", "implementer", api.WorkerSummaryStatusOpen)); err != nil {
		testutil.FailErr(t, "ProjectWorkerCard", err)
	}

	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)
	if len(msgs) != 3 {
		t.Fatalf("msgs = %d want task, answer_decision, and host summary", len(msgs))
	}
	var taskRow, decision, summaryRow *api.Message
	for i := range msgs {
		switch {
		case msgs[i].ID == "decision-row":
			decision = &msgs[i]
		case msgs[i].ID == "task-row":
			taskRow = &msgs[i]
		case msgs[i].Role == api.MessageRoleUser && msgs[i].Origin == api.MessageOriginHost && msgs[i].WorkerSummary != nil:
			summaryRow = &msgs[i]
		}
	}
	if decision == nil {
		t.Fatal("answer_decision row missing")
	}
	if decision.Content != decisionJSON {
		t.Fatalf("answer_decision content mutated: %q", decision.Content)
	}
	if decision.WorkerSummary != nil {
		t.Fatalf("answer_decision row must not carry worker_summary: %#v", decision.WorkerSummary)
	}
	if taskRow == nil || taskRow.Content != enqueueJSON || taskRow.WorkerSummary != nil {
		t.Fatalf("task dispatch row mutated: %+v", taskRow)
	}
	if summaryRow == nil || summaryRow.WorkerSummary.WorkerID != jobID {
		t.Fatalf("host summary row = %+v", summaryRow)
	}
	if !strings.Contains(summaryRow.Content, "<task ") {
		t.Fatalf("summary row content = %q want the completion envelope as the model-facing body", summaryRow.Content)
	}
	page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, parent.ID, api.TranscriptPageQuery{Limit: 10})
	testutil.FailErr(t, "GetTranscriptPage", err)
	var projectedTask, projectedDecision *api.Message
	for i := range page.Messages {
		switch page.Messages[i].ID {
		case "task-row":
			projectedTask = &page.Messages[i]
		case "decision-row":
			projectedDecision = &page.Messages[i]
		}
	}
	if projectedDecision == nil || projectedDecision.WorkerSummary != nil {
		t.Fatalf("projected answer_decision row must not carry worker_summary: %+v", projectedDecision)
	}
	if projectedTask == nil || projectedTask.WorkerSummary == nil || projectedTask.WorkerSummary.WorkerID != jobID {
		t.Fatalf("projected task row summary = %+v", projectedTask)
	}
}
