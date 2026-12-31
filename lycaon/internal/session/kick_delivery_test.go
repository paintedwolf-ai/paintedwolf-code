package session_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// fixedJobs serves fixed worker jobs by id.
type fixedJobs map[string]*api.WorkerTask

func (fixedJobs) ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return nil, nil
}

func (fixedJobs) ListPendingOutcomesForParent(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (fixedJobs) ListPendingOverlaysForParent(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (fixedJobs) ParentGeneration(context.Context, string) (int64, error) { return 0, nil }

func (fixedJobs) List(context.Context, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return nil, nil
}

func (fixedJobs) DatabaseAssignment(context.Context, string, string, string) (string, int64, error) {
	return "", 0, workspace.ErrUnavailable
}

func (q fixedJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := q.Get(id)
	return task, found, nil
}

func (j fixedJobs) Get(jobID string) (*api.WorkerTask, bool) {
	task, ok := j[jobID]
	return task, ok
}

func TestTurnDeliversEveryQueuedKickAndDropsNoticesForFinishedRounds(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	st := storetest.New(t, testdbseed.DefaultProjectID)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	mgr := session.NewHost(st, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	wirePromptTestManager(t, mgr)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	mgr.SetWorkerQueue(fixedJobs{
		"job-running":  {ID: "job-running", Status: api.WorkerStatusRunning},
		"job-finished": {ID: "job-finished", Status: api.WorkerStatusComplete},
	}, nil, nil)

	ctx := context.Background()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	mgr.Coordinator.Guidance.Emit(ctx, sess.ID, anchor.ComposeDone, anchor.Envelope{})
	for _, job := range []string{"job-finished", "job-running"} {
		facts := kick.WorkerRoundNoticeFacts{JobID: job, Worker: job, AgentType: "implementer", Kind: kick.RoundNoticeConsumption, ModelCalls: 40}
		mgr.Coordinator.Guidance.Emit(ctx, sess.ID, anchor.WorkerRoundNotice, anchor.Envelope{Subject: job, WorkerRoundNotice: &facts})
	}
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "continue"); err != nil {
		testutil.FailErr(t, "prompt", err)
	}
	var delivered []string
	for _, msg := range rec.LastRequest().Messages {
		switch {
		case strings.Contains(msg.Content, "Compose succeeded"):
			delivered = append(delivered, "compose")
		case strings.Contains(msg.Content, "`job-running`"):
			delivered = append(delivered, "job-running")
		case strings.Contains(msg.Content, "`job-finished`"):
			delivered = append(delivered, "job-finished")
		}
	}
	if strings.Join(delivered, ",") != "compose,job-running" {
		t.Fatalf("delivered kicks = %v, want the older compose kick and the running round's notice", delivered)
	}
	if id, ok := mgr.Runner.Coordinator.Kicks().PeekPendingKickID(sess.ID); ok {
		t.Fatalf("kick %q still queued after the turn", id)
	}
}

func TestWorkerParentDeliveryPreservesFrozenDecision(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "worker-feedback.db")
	sessionStore := store.NewSQL(database)
	mgr := session.NewHost(sessionStore, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	parent, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := sessionStore.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	rule := &oar.Rule{SpecVersion: "1.0", ID: "CHANGED_POLICY", Code: policycodetest.Declare(t, "CHANGED_POLICY"), Kind: oar.KindPolicy, Anchor: oar.AnchorWorkerReportCheck, Effect: oarcore.EffectBlock, Enforcement: "enforce", OnError: "fail_closed", OnFire: []oar.OnFireAction{oar.OnFireIncrementCounter}, Copy: oar.Copy{What: "Changed after queue commit"}}
	pipeline := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorWorkerReportCheck)
	mgr.SetOARPipeline(pipeline, oar.NewRenderer(nil, nil))
	frozen := api.WorkerResult{Status: "partial", HintCode: "ORIGINAL_POLICY", Summary: "Retained work", PolicyFeedback: &api.WorkerPolicyFeedback{Code: "ORIGINAL_POLICY", Effect: "block", Copy: map[string]string{"what": "Original {{ literal }}", "cause": "Original measured facts", "why": "Preserve observation", "fix": "Inspect retained result", "instead": "Report uncertainty"}}, Grounding: &api.CitationGrounding{Traced: false}, ReportEvaluated: true}
	data, err := json.Marshal(frozen)
	testutil.FailErr(t, "persist result", err)
	var result api.WorkerResult
	testutil.FailErr(t, "reload result", json.Unmarshal(data, &result))
	testdbseed.InsertWorkerJob(t, database, "job-feedback", child.ID)
	status, err := mgr.Workers.Results.ProjectResult(t.Context(), workeroutcomes.SummaryInput{JobID: "job-feedback", ChildSessionID: child.ID, ParentSessionID: parent.ID, AgentType: "implementer"}, result)
	testutil.FailErr(t, "project frozen result", err)
	if status != "partial" {
		t.Fatalf("partial result promoted to %s", status)
	}
	if n := pipeline.Counters().Get(child.ID, rule.Qualified(), oar.CounterFire); n != 0 {
		t.Fatalf("parent generated %d new policy occurrences", n)
	}
	messages, err := sessionStore.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read parent projection", err)
	found := false
	for _, message := range messages {
		if strings.Contains(message.Content, "Original {{ literal }}") && strings.Contains(message.Content, "ORIGINAL_POLICY") {
			found = true
		}
		if strings.Contains(message.Content, "CHANGED_POLICY") {
			t.Fatal("parent substituted current policy")
		}
	}
	if !found {
		t.Fatalf("frozen feedback missing in parent messages: %+v", messages)
	}
}

func TestAppendWorkerSummaryDoesNotEchoEnvelopeInAssistantProse(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child session", err)
	jobID := "550e8400-e29b-41d4-a716-446655440000"
	enqueueJSON := `{"agent_type":"implementer","job_id":"` + jobID + `","status":"enqueued"}`
	tr := guidance.ComposeToolResult(enqueueJSON, guidance.ToolResultFacts{})
	guidance.ApplyTaskDispatchMetadata("task", tr, &api.WorkerDispatch{WorkerID: jobID, AgentType: "implementer"})
	if err := store.Transcript.AppendMessages(ctx, parent.ID, api.Message{
		ID:         "tool-1",
		Role:       api.MessageRoleTool,
		Content:    enqueueJSON,
		ToolResult: tr,
	}); err != nil {
		testutil.FailErr(t, "AppendMessages", err)
	}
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
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleAssistant || msg.WorkerSummary == nil {
			continue
		}
		if strings.Contains(msg.Content, "<task") {
			t.Fatalf("assistant must not echo worker envelope: %q", msg.Content)
		}
	}
	var dispatchOK, finalized bool
	for _, msg := range msgs {
		if msg.ID == "tool-1" {
			if msg.Role != api.MessageRoleTool || msg.Content != enqueueJSON || msg.WorkerSummary != nil {
				t.Fatalf("dispatch tool row mutated: %+v", msg)
			}
			dispatchOK = true
		}
		if msg.Role == api.MessageRoleUser && msg.Origin == api.MessageOriginHost && msg.WorkerSummary != nil {
			if !strings.Contains(msg.Content, `<task `) || strings.Contains(msg.Content, jobID) {
				t.Fatalf("summary body must carry the completion envelope without the job, got %q", msg.Content)
			}
			if msg.WorkerSummary.WorkerID == jobID && strings.Contains(msg.WorkerSummary.Envelope, `<task `) {
				if msg.WorkerSummary.ChildSessionID != child.ID {
					t.Fatalf("worker_summary child_session_id = %q want %q", msg.WorkerSummary.ChildSessionID, child.ID)
				}
				finalized = true
			}
		}
	}
	if !dispatchOK {
		t.Fatal("missing immutable dispatch tool-1 row")
	}
	if !finalized {
		t.Fatal("expected completion envelope on host worker_summary")
	}
	page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, parent.ID, api.TranscriptPageQuery{Limit: 10})
	testutil.FailErr(t, "GetTranscriptPage", err)
	var projected *api.WorkerSummaryMeta
	for _, msg := range page.Messages {
		if msg.ID == "tool-1" {
			projected = msg.WorkerSummary
		}
	}
	if projected == nil || projected.WorkerID != jobID || !strings.Contains(projected.Envelope, `<task `) {
		t.Fatalf("projected tool-1 summary = %+v want completion envelope", projected)
	}
}

func TestAppendWorkerSummaryProjectsEnvelopeToModel(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "security-reviewer"})
	testutil.FailErr(t, "create child session", err)
	jobID := "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
	enqueueJSON := `{"agent_type":"security-reviewer","job_id":"` + jobID + `","status":"enqueued"}`
	tr := guidance.ComposeToolResult(enqueueJSON, guidance.ToolResultFacts{})
	guidance.ApplyTaskDispatchMetadata("task", tr, &api.WorkerDispatch{WorkerID: jobID, AgentType: "security-reviewer"})
	if err := store.Transcript.AppendMessages(ctx, parent.ID, api.Message{
		ID:         "tool-1",
		Role:       api.MessageRoleTool,
		Content:    enqueueJSON,
		ToolResult: tr,
	}); err != nil {
		testutil.FailErr(t, "AppendMessages", err)
	}
	const finding = "urlscan API key is a test fixture, not a live secret"
	testdbseed.InsertWorkerJob(t, store.DB(), jobID, child.ID)
	if _, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		Status:         string(api.WorkerSummaryStatusComplete),
		Summary:        finding,
		JobID:          jobID,
		ChildSessionID: child.ID,
		AgentType:      "security-reviewer",
	}); err != nil {
		testutil.FailErr(t, "AppendWorkerSummary", err)
	}
	msgs, err := store.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "GetMessages", err)

	projected := transcript.Project(msgs)
	var body string
	for _, msg := range projected {
		if msg.Role == api.MessageRoleUser && msg.Origin == api.MessageOriginHost && strings.Contains(msg.Content, "<task ") {
			body = msg.Content
		}
	}
	if body == "" {
		t.Fatal("no projected host worker summary message carried the worker completion")
	}
	if !strings.Contains(body, finding) {
		t.Fatalf("projected worker result dropped the summary; body = %q", body)
	}
	if strings.Contains(body, `"status":"enqueued"`) {
		t.Fatalf("projected body still claims the worker is enqueued; body = %q", body)
	}
}

func TestTwoUserStoppedBackgroundCommandsBetweenTurnsDeliverBothToNextTurn(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	st := storetest.New(t, testdbseed.DefaultProjectID)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	mgr := session.NewHost(st, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	wirePromptTestManager(t, mgr)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))

	ctx := context.Background()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	now := time.Now().UTC()
	mgr.Processes.HandleCommandCompletion(ctx, bgprocess.Completion{
		SessionID:         sess.ID,
		Handle:            "bg-1",
		OriginTool:        "command",
		TerminationReason: bgprocess.TerminationStoppedByUser,
		ExitCode:          -1,
		FinishedAt:        now,
		Stages:            []hostcmd.StageResult{{Command: "npm run dev"}},
	})
	mgr.Processes.HandleCommandCompletion(ctx, bgprocess.Completion{
		SessionID:         sess.ID,
		Handle:            "bg-2",
		OriginTool:        "command",
		TerminationReason: bgprocess.TerminationStoppedByUser,
		ExitCode:          -1,
		FinishedAt:        now,
		Stages:            []hostcmd.StageResult{{Command: "tail -f app.log"}},
	})

	_, err = mgr.Submissions.Prompt(ctx, sess.ID, "status")
	testutil.FailErr(t, "prompt", err)

	var combined strings.Builder
	for _, msg := range rec.LastRequest().Messages {
		combined.WriteString(msg.Content)
		combined.WriteByte('\n')
	}
	got := combined.String()
	for _, want := range []string{
		"handle=bg-1",
		"command=npm run dev",
		"handle=bg-2",
		"command=tail -f app.log",
		"termination=stopped_by_user",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("next turn messages missing %q:\n%s", want, got)
		}
	}
}

func TestAbortPreservesUnconsumedProcessFinishedKickWithoutAutoStartingTurn(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	st := storetest.New(t, testdbseed.DefaultProjectID)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	mgr := session.NewHost(st, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	wirePromptTestManager(t, mgr)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))

	ctx := context.Background()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "set busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	mgr.Coordinator.Guidance.Emit(ctx, sess.ID, anchor.ComposeDone, anchor.Envelope{})
	mgr.Processes.HandleCommandCompletion(ctx, bgprocess.Completion{
		SessionID:         sess.ID,
		Handle:            "bg-9",
		OriginTool:        "command",
		TerminationReason: bgprocess.TerminationStoppedByUser,
		ExitCode:          -1,
		FinishedAt:        time.Now().UTC(),
		Stages:            []hostcmd.StageResult{{Command: "python3 -m http.server 8080"}},
	})

	testutil.FailErr(t, "abort turn", mgr.Stops.Abort(ctx, sess.ID, "user stopped"))
	if got := len(rec.AllRequests()); got != 0 {
		t.Fatalf("abort auto-started %d LLM requests, want 0", got)
	}
	afterAbort, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session after abort", err)
	if afterAbort.Status != api.SessionStatusIdle {
		t.Fatalf("session status after abort = %q, want idle", afterAbort.Status)
	}
	if id, ok := mgr.Runner.Coordinator.Kicks().PeekPendingKickID(sess.ID); !ok || id != "coordinator-process-finished" {
		t.Fatalf("pending kick after abort = (%q, %v), want coordinator-process-finished", id, ok)
	}

	_, err = mgr.Submissions.Prompt(ctx, sess.ID, "continue")
	testutil.FailErr(t, "prompt after abort", err)
	var combined strings.Builder
	for _, msg := range rec.LastRequest().Messages {
		combined.WriteString(msg.Content)
		combined.WriteByte('\n')
	}
	got := combined.String()
	if strings.Contains(got, "Compose succeeded") {
		t.Fatalf("aborted turn's compose kick leaked into next turn:\n%s", got)
	}
	for _, want := range []string{"handle=bg-9", "command=python3 -m http.server 8080", "termination=stopped_by_user"} {
		if !strings.Contains(got, want) {
			t.Fatalf("next turn after abort missing %q:\n%s", want, got)
		}
	}
}
