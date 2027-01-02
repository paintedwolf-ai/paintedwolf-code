package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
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
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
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

// unreadJobs cannot read one job while broken is set.
type unreadJobs struct {
	fixedJobs
	broken *string
}

func (q unreadJobs) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	if id == *q.broken {
		return nil, false, errors.New("the job cannot be read")
	}
	return q.fixedJobs.ReadTask(ctx, id)
}

// A notice whose round cannot be read waits for a later turn. It keeps back
// neither the person's message nor the notices queued behind it.
func TestAnUnreadNoticeWaitsWithoutKeepingBackAMessage(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	for _, readable := range []bool{true, false} {
		t.Run(fmt.Sprintf("readable neighbour=%t", readable), func(t *testing.T) {
			ctx := t.Context()
			st := storetest.New(t, testdbseed.DefaultProjectID)
			rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
			mgr := session.NewHost(st, session.Models{Client: rec, Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
			oartest.InstallCloseoutPolicy(t, mgr)
			wirePromptTestManager(t, mgr)
			testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
			mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
			broken := "job-unread"
			mgr.SetWorkerQueue(unreadJobs{broken: &broken, fixedJobs: fixedJobs{
				"job-unread": {ID: "job-unread", Status: api.WorkerStatusRunning},
				"job-other":  {ID: "job-other", Status: api.WorkerStatusRunning},
			}}, nil, nil)
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			jobs, first := []string{"job-unread"}, []string(nil)
			if readable {
				jobs, first = append(jobs, "job-other"), []string{"job-other"}
			}
			for _, job := range jobs {
				facts := kick.WorkerRoundNoticeFacts{JobID: job, Worker: job, AgentType: "implementer", Kind: kick.RoundNoticeConsumption, ModelCalls: 40}
				mgr.Coordinator.Guidance.Emit(ctx, sess.ID, anchor.WorkerRoundNotice, anchor.Envelope{Subject: job, WorkerRoundNotice: &facts})
			}

			for turn, want := range [][]string{first, append(slices.Clone(first), "job-unread")} {
				text := fmt.Sprintf("message %d", turn)
				_, err = mgr.Submissions.Prompt(ctx, sess.ID, text)
				testutil.FailErr(t, "prompt", err)
				messages, err := st.Transcript.GetMessages(ctx, sess.ID)
				testutil.FailErr(t, "read messages", err)
				var told []string
				accepted := false
				for _, msg := range messages {
					accepted = accepted || msg.Content == text
					for _, job := range jobs {
						if strings.Contains(msg.Content, "`"+job+"`") {
							told = append(told, job)
						}
					}
				}
				if !accepted || !slices.Equal(told, want) {
					t.Fatalf("turn %d: message accepted = %t, told %v, want %v", turn, accepted, told, want)
				}
				broken = ""
			}
		})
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

// endCommand records a command of the session that ended for reason, and
// reports it as the running host does.
func endCommand(t *testing.T, mgr *session.Host, sessionID, handle, command, tail string, reason bgprocess.TerminationReason) {
	t.Helper()
	at := time.Now().UTC()
	run, err := mgr.Processes.Runs.Start(t.Context(), processruns.Start{
		Handle: handle, SessionID: sessionID, Mode: "background", Command: command, StartedAt: at, Backgrounded: true,
	})
	testutil.FailErr(t, "record start", err)
	end := processruns.Stopped(processruns.Reason(reason))
	end.At = at
	_, err = mgr.Processes.Runs.End(t.Context(), run, end)
	testutil.FailErr(t, "record end", err)
	mgr.Processes.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID: sessionID, Handle: handle, Attempt: run.Attempt, OriginTool: "command", TerminationReason: reason,
		ExitCode: -1, FinishedAt: at, Tail: tail, Stages: []hostcmd.StageResult{{Command: command}},
	})
}

// The session learns in one message what every command did, whether a person
// stopped it, its app was quit or its host died, also after an abort dropped
// the aborted turn's own guidance.
func TestNextTurnShowsEveryEndedCommandInOneMessage(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	for _, aborted := range []bool{false, true} {
		t.Run(fmt.Sprintf("aborted=%t", aborted), func(t *testing.T) {
			st := storetest.New(t, testdbseed.DefaultProjectID)
			rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
			mgr := session.NewHost(st, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
			oartest.InstallCloseoutPolicy(t, mgr)
			wirePromptTestManager(t, mgr)
			testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
			mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
			commands := bgprocess.NewRegistry(bgprocess.Config{}, bgprocess.Hooks{})
			commands.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
			mgr.SetBackgroundRegistry(commands)
			ctx := t.Context()
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			mgr.Coordinator.Guidance.Emit(ctx, sess.ID, anchor.ComposeDone, anchor.Envelope{})
			endCommand(t, mgr, sess.ID, "bg-1", "npm run dev", "", bgprocess.TerminationStoppedByUser)
			endCommand(t, mgr, sess.ID, "bg-2", "tail -f app.log", "", bgprocess.TerminationAppQuit)
			earlier := processruns.New(st.DB(), "earlier-boot", func(_ context.Context, start processruns.Start) string { return start.Command })
			_, err = earlier.Start(ctx, processruns.Start{
				Handle: "bg-3", SessionID: sess.ID, Mode: "background", Command: "python3 -m http.server", StartedAt: time.Now(), Backgrounded: true,
			})
			testutil.FailErr(t, "record lost command", err)
			testutil.FailErr(t, "recover lost commands", mgr.Processes.Runs.RecoverLost(ctx))
			if aborted {
				testutil.FailErr(t, "set busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
				testutil.FailErr(t, "abort turn", mgr.Stops.Abort(ctx, sess.ID, "user stopped"))
			}
			if got := len(rec.AllRequests()); got != 0 {
				t.Fatalf("the ends started %d requests by themselves", got)
			}
			for range 2 {
				_, err = mgr.Submissions.Prompt(ctx, sess.ID, "status")
				testutil.FailErr(t, "prompt", err)
			}
			var reports []string
			compose := false
			for _, request := range rec.AllRequests() {
				compose = compose || slices.ContainsFunc(request.Messages, func(msg api.Message) bool { return strings.Contains(msg.Content, "Compose succeeded") })
			}
			for _, msg := range rec.LastRequest().Messages {
				if strings.Contains(msg.Content, "handle=bg-") {
					reports = append(reports, msg.Content)
				}
			}
			if compose == aborted {
				t.Fatalf("the interrupted turn's own guidance was kept: %t", compose)
			}
			if len(reports) != 1 {
				t.Fatalf("ended commands reported in %d messages: %q", len(reports), reports)
			}
			for _, want := range []string{
				"handle=bg-1", "npm run dev", "termination=stopped_by_user",
				"handle=bg-2", "tail -f app.log", "reason=app_quit",
				"handle=bg-3", "python3 -m http.server", "state=lost",
			} {
				if !strings.Contains(reports[0], want) {
					t.Fatalf("report missing %q:\n%s", want, reports[0])
				}
			}
			stored, err := st.Transcript.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "read messages", err)
			told := slices.DeleteFunc(stored, func(msg api.Message) bool { return !strings.Contains(msg.Content, "handle=bg-") })
			if len(told) != 1 {
				t.Fatalf("two turns told the ended commands %d times", len(told))
			}
			if owed, err := owedresults.Open(ctx, st.DB(), sess.ID); err != nil || len(owed) != 0 {
				t.Fatalf("still owed after the report: %+v, %v", owed, err)
			}
		})
	}
}

// A command whose record is gone or cannot be read keeps no other command from
// being told, wherever it stands among them.
func TestEveryReadableEndIsToldBesideOnesThatAreNot(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	for _, order := range [][]string{{"gone", "unreadable", "a", "b"}, {"a", "gone", "b", "unreadable"}, {"gone", "unreadable"}} {
		t.Run(strings.Join(order, ","), func(t *testing.T) {
			ctx := t.Context()
			st := storetest.New(t, testdbseed.DefaultProjectID)
			rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
			mgr := session.NewHost(st, session.Models{Client: rec, Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
			oartest.InstallCloseoutPolicy(t, mgr)
			wirePromptTestManager(t, mgr)
			testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
			mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			for _, name := range order {
				endCommand(t, mgr, sess.ID, "bg-"+name, "make", "", bgprocess.TerminationStoppedByUser)
			}
			_, err = st.DB().ExecContext(ctx, `DELETE FROM process_runs WHERE handle = 'bg-gone'`)
			testutil.FailErr(t, "lose a record", err)
			_, err = st.DB().ExecContext(ctx, `UPDATE process_runs SET ended_at = 'damaged' WHERE handle = 'bg-unreadable'`)
			testutil.FailErr(t, "damage a record", err)

			_, err = mgr.Submissions.Prompt(ctx, sess.ID, "status")
			testutil.FailErr(t, "prompt", err)
			var told []string
			for _, msg := range rec.LastRequest().Messages {
				for _, name := range order {
					if strings.Contains(msg.Content, "handle=bg-"+name+" ") {
						told = append(told, name)
					}
				}
			}
			want := slices.DeleteFunc(slices.Clone(order), func(name string) bool { return name == "gone" || name == "unreadable" })
			if !slices.Equal(told, want) {
				t.Fatalf("told %v, want %v", told, want)
			}
			if owed, err := owedresults.Open(ctx, st.DB(), sess.ID); err != nil || len(owed) != 1 || owed[0].SourceID != "bg-unreadable" {
				t.Fatalf("still owed: %+v, %v; want only the unreadable end", owed, err)
			}
		})
	}
}

// A worker's question reaches its coordinator once the worker's turn has ended,
// because it cannot be answered before. A coordinator turn that comes earlier
// leaves it owed.
func TestAQuestionIsShownOnceItCanBeAnswered(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	mgr := session.NewHost(st, session.Models{Client: rec, Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	wirePromptTestManager(t, mgr)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	parent, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	child, err := st.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	queue, reads := workertest.OnDatabase(t, st.DB(), 1)
	mgr.SetWorkerQueue(reads, queue, queue.Branches)
	jobID, err := queue.Enqueue(ctx, api.WorkerTask{AgentType: "implementer", ParentSessionID: parent.ID, ProjectID: parent.ProjectID, Prompt: "work", Brief: "work", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue worker", err)
	job, err := queue.ClaimNext(ctx, worker.ClaimRequest{ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	testutil.FailErr(t, "bind child", queue.SetChildSessionID(ctx, jobID, child.ID))
	testdbseed.InsertWorkerRound(t, st.DB(), jobID)

	owed := func() int {
		rows, err := owedresults.Open(ctx, st.DB(), parent.ID)
		testutil.FailErr(t, "read owed results", err)
		return len(rows)
	}
	kicked := func() int {
		messages, err := st.Transcript.GetMessages(ctx, parent.ID)
		testutil.FailErr(t, "read messages", err)
		return len(slices.DeleteFunc(messages, func(msg api.Message) bool { return msg.WorkerID != jobID }))
	}
	_, err = sessiondecisions.NewSQL(st.DB()).Put(ctx, api.WorkerDecisionRequest{ChildSessionID: child.ID, WorkerID: jobID, Question: "Which?", Options: []string{"A", "B"}})
	testutil.FailErr(t, "ask", err)
	_, err = mgr.Submissions.Prompt(ctx, parent.ID, "status")
	testutil.FailErr(t, "prompt while the worker's turn runs", err)
	if owed() != 1 || kicked() != 0 {
		t.Fatalf("before the turn ended: %d owed, %d messages about it; want 1 and 0", owed(), kicked())
	}
	_, err = queue.Complete(ctx, job, api.WorkerResult{Status: "needs_decision"})
	testutil.FailErr(t, "end the worker's turn", err)
	_, err = mgr.Submissions.Prompt(ctx, parent.ID, "status")
	testutil.FailErr(t, "prompt after the worker's turn", err)
	if owed() != 0 || kicked() != 1 {
		t.Fatalf("after the turn ended: %d owed, %d messages about it; want 0 and 1", owed(), kicked())
	}
}

// However many commands ended with however much output, no message is longer
// than the model may read at once. The oldest are named first, what is left out
// is counted and stays owed, and later turns show it.
func TestEndedCommandsLeaveOutWhatDoesNotFit(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	const limit = 12_000
	for _, commands := range []int{1, 3, 20, 200} {
		t.Run(fmt.Sprintf("%d commands", commands), func(t *testing.T) {
			st := storetest.New(t, testdbseed.DefaultProjectID)
			rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
			limits := settings.DefaultSessionLimits()
			limits.MaxToolResultBytes = limit
			mgr := session.NewHost(st, session.Models{Client: rec, Limits: limits}, toolstest.NewRegistry())
			oartest.InstallCloseoutPolicy(t, mgr)
			wirePromptTestManager(t, mgr)
			testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
			mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
			sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			for i := range commands {
				endCommand(t, mgr, sess.ID, fmt.Sprintf("bg-%d", i), "make", strings.Repeat("one line of output\n", 200), bgprocess.TerminationStoppedByUser)
			}
			named := 0
			for turn := 0; named < commands; turn++ {
				_, err = mgr.Submissions.Prompt(t.Context(), sess.ID, "status")
				testutil.FailErr(t, "prompt", err)
				messages, report := rec.LastRequest().Messages, ""
				for _, msg := range messages {
					if strings.Contains(msg.Content, fmt.Sprintf("handle=bg-%d ", named)) {
						report = msg.Content
					}
				}
				if report == "" || len(report) > limit {
					t.Fatalf("turn %d: bg-%d is told in %d bytes, want at most %d", turn, named, len(report), limit)
				}
				first := named
				for named < commands && strings.Contains(report, fmt.Sprintf("handle=bg-%d ", named)) {
					named++
				}
				if named-first < min(3, commands-first) {
					t.Fatalf("turn %d names only %d commands", turn, named-first)
				}
				owed, err := owedresults.Open(t.Context(), st.DB(), sess.ID)
				testutil.FailErr(t, "read owed results", err)
				if len(owed) != commands-named {
					t.Fatalf("turn %d: %d still owed after %d of %d were named", turn, len(owed), named, commands)
				}
				stored, err := st.Transcript.GetMessages(t.Context(), sess.ID)
				testutil.FailErr(t, "read messages", err)
				told := slices.IndexFunc(stored, func(msg api.Message) bool {
					return strings.Contains(msg.Content, fmt.Sprintf("handle=bg-%d ", first))
				})
				if omitted := fmt.Sprintf("%d more command", len(owed)); told < 0 || (len(owed) > 0) != strings.Contains(stored[told].Content, omitted) {
					t.Fatalf("turn %d leaves out %d commands without saying so, in message %d of %+v", turn, len(owed), told, stored)
				}
			}
		})
	}
}
