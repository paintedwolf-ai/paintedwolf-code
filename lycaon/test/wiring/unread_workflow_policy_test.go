package wiring

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	"github.com/lycaon/lycaon/pkg/api"
)

var errUnreadable = errors.New("store cannot be read")

const (
	readRun      = "run"
	readWorkflow = "workflow"
	readVars     = "variables"
)

// unreadableRuns fails the one read it names.
type unreadableRuns struct {
	runstate.RunsRepository
	failing string
}

func (r *unreadableRuns) fail(read string) error {
	if r.failing == read {
		return errUnreadable
	}
	return nil
}

func (r *unreadableRuns) ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	if err := r.fail(readRun); err != nil {
		return nil, err
	}
	return r.RunsRepository.ActiveBySession(ctx, sessionID)
}

func (r *unreadableRuns) RunManifest(ctx context.Context, runID string) (string, error) {
	if err := r.fail(readWorkflow); err != nil {
		return "", err
	}
	return r.RunsRepository.RunManifest(ctx, runID)
}

func (r *unreadableRuns) GetScaffoldVars(ctx context.Context, runID string) (map[string]any, error) {
	if err := r.fail(readVars); err != nil {
		return nil, err
	}
	return r.RunsRepository.GetScaffoldVars(ctx, runID)
}

// Whatever a workflow phase would restrict is held with the failed read as its
// reason while the restriction cannot be read, and is free of it once it can.
func TestUnreadWorkflowPolicyHoldsWhatItGoverns(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "governed", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID: "work", CompleteWhen: "gates_satisfied", Next: "report",
			Gates:        []string{"evidence_passed:verify", "evidence_passed:review"},
			ReviewLoop:   &workflowdef.ReviewLoopDef{EvidenceKey: "review"},
			ParallelTask: &workflowdef.ParallelTask{MaxWorkers: 1, MaxReadWorkers: 1, MaxWriteWorkers: 1},
		}, {
			ID: "report", Gates: []string{"topology_report_delivered"}, CompleteWhen: "gates_satisfied",
		}},
	})
	h := BuildForTest(t, WithoutCoordinatorLoop(), WithManifestRegistry(map[string]workflowdef.Manifest{"governed@1.0.0": manifest}))
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "governed"))
	testutil.FailErr(t, "create session", err)
	manager := h.Workflows.Manager
	_, err = manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "Do the work."})
	testutil.FailErr(t, "start run", err)

	runs := &unreadableRuns{RunsRepository: manager.Store.Runs}
	manager.Policy.Runs, manager.Ambient.Runs, manager.Resolver.Runs = runs, runs, runs

	host := h.Sessions.Manager
	guards := host.Coordinator.Guards
	draft := guidance.ParseCloseoutDraft("Done.", citationmd.Options{})
	const surface = "implement_investigate"
	refusal := func(reject *guidance.Refusal, blocked bool) error {
		if !blocked || reject == nil {
			return nil
		}
		return reject
	}
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, SessionMode: "agent"}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
	testutil.FailErr(t, "build coordinator reader", err)
	places := map[string]struct {
		reads []string
		ask   func() error
	}{
		"finish without a review verdict": {[]string{readRun, readWorkflow, readVars}, func() error {
			return refusal(guards.MissingVerdict(ctx, sess, true, true))
		}},
		"finish before the report phase": {[]string{readRun, readWorkflow}, func() error {
			return refusal(guards.BeforeReportPhase(ctx, sess, draft, surface, true))
		}},
		"finish without the phase's check": {[]string{readRun, readWorkflow}, func() error {
			return refusal(guards.SourceEvidence(ctx, sess, nil, surface, true))
		}},
		"task dispatch": {[]string{readRun, readWorkflow}, func() error {
			return workeradmission.ObserveTaskDispatch(ctx, guards.WorkerAdmission(), sess, workeradmission.TaskIdentity{}, oartest.ToolCallContext("workers.insert", nil))
		}},
		"task while a question may be open": {[]string{readRun, readWorkflow, readVars}, func() error {
			err := guards.BeforeWorkerRow(ctx, sess.ID, TaskToolArgs(orchestration.ProfilePathExplorer, "Read the project.", "."), nil)
			return err
		}},
		"plan prerequisite": {[]string{readRun, readWorkflow}, func() error {
			_, err := guards.ProgramProgressState(ctx, sess.ID)
			return err
		}},
		"tool profile": {[]string{readRun, readWorkflow}, func() error {
			_, err := host.Profiles.PromptToolProfile(ctx, sess)
			return err
		}},
		"tool breadth": {[]string{readRun, readWorkflow}, func() error {
			_, err := host.ToolContext.Build(ctx, sess, prompts.CoordinatorProfileID, inject.Machine{})
			return err
		}},
		"gate guidance": {[]string{readRun, readWorkflow}, func() error {
			_, err := host.Coordinator.Guidance.GateObligations(ctx, sess.ID, inject.CoordinatorTurnFrame{}, reader)
			return err
		}},
	}
	for _, failing := range []string{"", readRun, readWorkflow, readVars, ""} {
		runs.failing = failing
		for name, place := range places {
			var unread *noticeerr.UnreadError
			held := errors.As(place.ask(), &unread)
			if want := slices.Contains(place.reads, failing); held != want {
				t.Errorf("%s held for the failed read = %v while the %q read fails, want %v", name, held, failing, want)
			}
		}
	}
}

// chatWithWorkflow is a chat with a running workflow, whose reads can fail, and
// a model that answers in prose. No wake opens a turn there.
func chatWithWorkflow(t *testing.T) (*Harness, *api.Session, *unreadableRuns, *llmtest.RecordingClient) {
	t.Helper()
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "chatty", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{ID: "work", CompleteWhen: "gates_satisfied", Gates: []string{"evidence_passed:verify"}}},
	})
	model := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "Here is what I found."}}}))
	h := BuildForTest(t, WithLLMClient(model), WithoutCoordinatorLoop(), WithManifestRegistry(map[string]workflowdef.Manifest{"chatty@1.0.0": manifest}))
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, h.ProjectDir(t, "chatty"))
	testutil.FailErr(t, "create session", err)
	manager := h.Workflows.Manager
	_, err = manager.Starts.StartHuman(h.OwnerCtx(t, t.Context()), sess.ID, api.StartWorkflowRunRequest{WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, Request: "Do the work."})
	testutil.FailErr(t, "start run", err)
	runs := &unreadableRuns{RunsRepository: manager.Store.Runs}
	manager.Policy.Runs, manager.Resolver.Runs = runs, runs
	return h, sess, runs, model
}

// A person's message that arrives while the workflow cannot be read is kept
// with the reason, and the next one goes on once it can be.
func TestAMessageBeforeAnUnreadWorkflowIsKept(t *testing.T) {
	h, sess, runs, model := chatWithWorkflow(t)
	ctx := h.OwnerCtx(t, t.Context())
	host := h.Sessions.Manager

	runs.failing = readWorkflow
	held, err := host.Submissions.Prompt(ctx, sess.ID, "Look at the parser.")
	testutil.FailErr(t, "send a message while the workflow is unread", err)
	if !held.IsCloseoutBlocked() || len(model.AllRequests()) != 0 {
		t.Fatalf("held turn = %+v after %d model calls", held, len(model.AllRequests()))
	}
	kept, reasons := 0, 0
	messages, err := host.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read messages", err)
	for _, message := range messages {
		if message.Role == api.MessageRoleUser && message.Content == "Look at the parser." {
			kept++
		}
		if message.HostSignalID == turnsettlement.WorkflowUnreadCode {
			reasons++
		}
	}
	if kept != 1 || reasons != 1 {
		t.Fatalf("message kept %d times with %d reasons", kept, reasons)
	}

	runs.failing = ""
	_, err = host.Submissions.Prompt(ctx, sess.ID, "Go on.")
	testutil.FailErr(t, "send a message once the workflow is readable", err)
	if len(model.AllRequests()) == 0 {
		t.Fatal("the chat did not go on")
	}
}

// A run in a phase its workflow does not have can be opened, says that it
// cannot continue, and can be left.
func TestARunOutsideItsWorkflowCanBeLeft(t *testing.T) {
	h, sess, runs, model := chatWithWorkflow(t)
	ctx := h.OwnerCtx(t, t.Context())
	host, manager := h.Sessions.Manager, h.Workflows.Manager
	run, err := runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "read run", err)
	_, err = h.DB.ExecContext(ctx, "UPDATE workflow_runs SET current_phase = ? WHERE id = ?", "gone", run.ID)
	testutil.FailErr(t, "put the run into another phase", err)

	shown, err := host.Coordinator.Context.RunContext(ctx, sess.ID)
	if err != nil || shown.RunID != run.ID || shown.CurrentPhase != "gone" {
		t.Fatalf("chat shows %+v, %v", shown, err)
	}
	_, err = host.Submissions.Prompt(ctx, sess.ID, "Go on.")
	if code, _ := noticeerr.CodeOf(err); code != api.NoticeCodeWorkflowPhaseMissing || len(model.AllRequests()) != 0 {
		t.Fatalf("message = %v after %d model calls", err, len(model.AllRequests()))
	}
	_, err = manager.Controls.Cancel(ctx, run.ID, "left")
	testutil.FailErr(t, "leave the run", err)
	_, err = host.Submissions.Prompt(ctx, sess.ID, "Go on.")
	testutil.FailErr(t, "send a message after leaving", err)
	if len(model.AllRequests()) == 0 {
		t.Fatal("the chat did not go on")
	}
}

// unreadOnce fails the first approval read after it is armed.
type unreadOnce struct {
	workflowruntime.ApprovalState
	armed atomic.Bool
}

func (a *unreadOnce) AwaitsHumanApproval(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (bool, error) {
	if a.armed.CompareAndSwap(true, false) {
		return false, errUnreadable
	}
	return a.ApprovalState.AwaitsHumanApproval(ctx, run, vars)
}

// One failed read of the approval holds the turn the host opened. Nobody
// writes, and the chat goes on with its next wake.
func TestTurnHeldByAnUnreadApprovalGoesOnWithTheNextWake(t *testing.T) {
	approvals := &unreadOnce{}
	script := &scriptedTurnLLM{steps: []scriptedTurnStep{{calls: func(modelcall.CompletionRequest) []api.ToolCall {
		approvals.armed.Store(true)
		return []api.ToolCall{{ID: "call-held", Name: "read", Args: map[string]any{"paths": []any{"README.md"}}}}
	}}}}
	h := BuildForTest(t, WithLLMClient(script), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "held"))
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)
	policy := h.Workflows.Manager.Policy
	approvals.ApprovalState = policy.Approvals
	policy.Approvals = approvals
	host := h.Sessions.Manager

	held, err := host.Submissions.LoopWake(ctx, sess.ID)
	testutil.FailErr(t, "run held turn", err)
	if !held.IsCloseoutBlocked() || held.CloseoutBlocked.Code != turnsettlement.WorkflowUnreadCode || held.CloseoutBlocked.Notice == "" {
		t.Fatalf("held turn = %+v", held)
	}
	if head, err := h.Store.Turns.LatestTurnHeadState(ctx, sess.ID); err != nil || head.Status != store.TurnStatusComplete {
		t.Fatalf("held turn is recorded as %+v, %v", head, err)
	}
	current, err := h.Store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read session", err)
	if current.Status != api.SessionStatusIdle {
		t.Fatalf("session after the held turn = %s", current.Status)
	}
	calls := len(script.snapshotRequests())

	_, err = host.Submissions.LoopWake(ctx, sess.ID)
	testutil.FailErr(t, "run next wake", err)
	if len(script.snapshotRequests()) == calls {
		t.Fatal("the next wake opened no turn")
	}
	msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read transcript", err)
	notices, unattempted := 0, 0
	for _, msg := range msgs {
		if msg.HostSignalID == turnsettlement.WorkflowUnreadCode {
			notices++
		}
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "call-held" && strings.Contains(msg.ToolResult.Content, "TOOL_BATCH_NOT_RUN") {
			unattempted++
		}
	}
	if notices != 1 || unattempted != 1 {
		t.Fatalf("notices = %d, unattempted calls = %d, want one each", notices, unattempted)
	}
}
