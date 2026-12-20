package workeroutcomes

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubDecisionLookup struct {
	req api.WorkerDecisionRequest
}

func (s stubDecisionLookup) GetByJob(context.Context, string) (api.WorkerDecisionRequest, bool, error) {
	return s.req, true, nil
}

type stubTaskLookup struct {
	task *api.WorkerTask
}

func (s stubTaskLookup) Get(string) (*api.WorkerTask, bool) {
	if s.task == nil {
		return nil, false
	}
	cp := *s.task
	return &cp, true
}

type repoTranscriptWriter struct {
	repo store.TranscriptRepository
}

func (w repoTranscriptWriter) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	return w.repo.AppendMessages(ctx, sessionID, msgs...)
}

func TestSummariesAppendDecisionIdentityBindsToOriginatingAttempt(t *testing.T) {
	ctx := t.Context()
	data := storetest.New(t, testdbseed.DefaultProjectID)
	parent, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := data.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)

	jobID := "job-decision-attempt"
	testutil.FailErr(t, "seed dispatch", data.Transcript.AppendMessages(ctx, parent.ID,
		api.Message{ID: "a1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "tc1", Name: "task"}}},
		api.Message{
			ID: "t1", Role: api.MessageRoleTool, Content: `{"job_id":"job-decision-attempt","status":"enqueued"}`,
			ToolResult: &api.ToolResult{
				Tool: "task", ToolCallID: "tc1", AssistantMessageID: "a1",
				Dispatch: &api.WorkerDispatch{WorkerID: jobID},
				Content:  `{"job_id":"job-decision-attempt","status":"enqueued"}`,
			},
		},
	))

	dec := stubDecisionLookup{req: api.WorkerDecisionRequest{
		ChildSessionID: child.ID,
		WorkerID:       jobID,
		Question:       "Keep current schema?",
		Options:        []string{"yes", "no"},
	}}
	cards := workerresults.NewCards(data.Transcript, repoTranscriptWriter{repo: data.Transcript}, nil, nil)
	newSummaries := func(tasks TaskReader) *Summaries {
		s := NewSummaries(SummaryPorts{
			SessionStore:    data.Sessions,
			TranscriptStore: stubWorkerTranscript{Transcript: data.Transcript},
			EvidenceStore:   data.Evidence,
			Limits:          stubSummaryLimits{},
			Verification:    stubSummaryVerification{},
			Resources:       stubSummaryResources{},
			Delivery:        stubSummaryDelivery{},
			Cards:           cards,
			Digests:         NewDigests(),
			Tasks:           tasks,
			Decisions:       dec,
			OverlayStatus: func(_ context.Context, status api.WorkerSummaryStatus, _ *api.WorkerTask) api.WorkerSummaryStatus {
				return status
			},
			OverlayPending: func(context.Context, *api.WorkerTask) bool { return false },
		})
		return s
	}

	input := SummaryInput{
		JobID:           jobID,
		Attempt:         2,
		ChildSessionID:  child.ID,
		AgentType:       "implementer",
		Status:          string(api.WorkerSummaryStatusNeedsDecision),
		ReportEvaluated: true,
	}

	// 1. Initial projection with originating attempt 2.
	status, err := newSummaries(stubTaskLookup{task: &api.WorkerTask{ID: jobID, Attempt: 2}}).Append(ctx, parent.ID, input)
	testutil.FailErr(t, "initial needs_decision append", err)
	if status != string(api.WorkerSummaryStatusNeedsDecision) {
		t.Fatalf("status = %q, want needs_decision", status)
	}

	// 2. Replay after queue loss (nil TaskReader) retains decision:attempt:2 and deduplicates.
	_, err = newSummaries(nil).Append(ctx, parent.ID, input)
	testutil.FailErr(t, "replay with nil tasks", err)

	// 3. Replay after a later attempt (Attempt: 3) starts still retains originating attempt 2.
	_, err = newSummaries(stubTaskLookup{task: &api.WorkerTask{ID: jobID, Attempt: 3}}).Append(ctx, parent.ID, input)
	testutil.FailErr(t, "replay after later attempt", err)

	msgs, err := data.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "get parent messages", err)
	wantID := workerresults.WorkerCompletionMessageID(parent.ID, jobID, "decision:attempt:2")
	var completionIDs []string
	for _, msg := range msgs {
		if api.IsWorkerCompletionRecordMessage(msg) {
			completionIDs = append(completionIDs, msg.ID)
		}
	}
	if len(completionIDs) != 1 || completionIDs[0] != wantID {
		t.Fatalf("completion rows = %v, want single [%s]", completionIDs, wantID)
	}

	// 4. Missing originating attempt fails closed even when a live task lookup exists.
	missingAttempt := input
	missingAttempt.Attempt = 0
	if _, err := newSummaries(stubTaskLookup{task: &api.WorkerTask{ID: jobID, Attempt: 3}}).Append(ctx, parent.ID, missingAttempt); err == nil {
		t.Fatal("expected error when needs_decision SummaryInput omits originating Attempt")
	}
}
