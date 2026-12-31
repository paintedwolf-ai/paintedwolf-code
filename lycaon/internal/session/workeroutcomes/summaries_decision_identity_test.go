package workeroutcomes

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/testdbfixture"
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
	err  error
}

func (s stubTaskLookup) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	if s.task == nil {
		return nil, false, s.err
	}
	cp := *s.task
	return &cp, true, s.err
}

type repoTranscriptWriter struct {
	repo store.TranscriptRepository
}

func (w repoTranscriptWriter) Append(ctx context.Context, sessionID string, msgs ...api.Message) error {
	return w.repo.AppendMessages(ctx, sessionID, msgs...)
}

func TestSummariesAppendDecisionIdentityBindsToOriginatingAttempt(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "sessions.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	data := store.NewSQL(database)
	parent, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := data.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)

	jobID := "job-decision-attempt"
	_, err = database.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, created_at) VALUES (?, ?, ?, ?, 'implementer', 'fixture', 'fixture', '2026-12-20T00:00:00Z')`, jobID, testdbseed.DefaultProjectID, parent.ID, child.ID)
	testutil.FailErr(t, "seed worker job", err)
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
	newSummaries := func(tasks workerresults.TaskLookup) *Summaries {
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

	// A job that cannot be read leaves no summary without its facts.
	unreadable := errors.New("job unreadable")
	if _, err := newSummaries(stubTaskLookup{err: unreadable}).Append(ctx, parent.ID, input); !errors.Is(err, unreadable) {
		t.Fatalf("append with an unreadable job = %v, want %v", err, unreadable)
	}
	unwritten, err := data.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "get parent messages", err)
	if slices.ContainsFunc(unwritten, api.IsWorkerCompletionRecordMessage) {
		t.Fatal("an unreadable job left a completion row")
	}

	// 1. Initial projection with originating attempt 2.
	status, err := newSummaries(stubTaskLookup{task: &api.WorkerTask{ID: jobID, Attempt: 2}}).Append(ctx, parent.ID, input)
	testutil.FailErr(t, "initial needs_decision append", err)
	if status != string(api.WorkerSummaryStatusNeedsDecision) {
		t.Fatalf("status = %q, want needs_decision", status)
	}

	// 2. Replay after queue loss (nil TaskLookup) retains decision:attempt:2 and deduplicates.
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

func (s stubTaskLookup) Get(string) (*api.WorkerTask, bool) {
	return s.task, s.task != nil && s.err == nil
}

func TestRoundRunningDropsNoticesOnlyForStoppedRounds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		tasks stubTaskLookup
		want  bool
	}{
		{"running", stubTaskLookup{task: &api.WorkerTask{Status: api.WorkerStatusRunning}}, true},
		{"finished", stubTaskLookup{task: &api.WorkerTask{Status: api.WorkerStatusComplete}}, false},
		{"no such job", stubTaskLookup{}, false},
		{"read failed", stubTaskLookup{err: errors.New("database is locked")}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			results := NewResults(ResultPorts{Tasks: tc.tasks})
			if got := results.RoundRunning(t.Context(), "job-1"); got != tc.want {
				t.Fatalf("RoundRunning = %v, want %v", got, tc.want)
			}
		})
	}
}
