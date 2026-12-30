package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type requestWorkflowView struct {
	stubWorkflowManifest
	request workflowfacts.ResolvedWorkflowRequest
	asked   *[]string
}

func (v requestWorkflowView) ResolvedRequest(_ context.Context, sessionID string) (workflowfacts.ResolvedWorkflowRequest, error) {
	if v.asked != nil {
		*v.asked = append(*v.asked, sessionID)
	}
	return v.request, nil
}

func TestTurnRequestDecidesAUserTurnForItsInstruction(t *testing.T) {
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	opening, text, ok := mgr.Coordinator.Loading.Request(t.Context(), promptinput.Input{TurnKind: turnkind.User, Text: "fix the flaky test"}, nil, "u1", workflowfacts.ResolvedWorkflowRequest{})
	if !ok || opening != "u1" || text != "fix the flaky test" {
		t.Fatalf("user turn = %q %q %v", opening, text, ok)
	}
}

func TestTurnRequestDecidesAParkedRequestOnItsFirstHostTurn(t *testing.T) {
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	history := []api.Message{
		{ID: "slash", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "/security-survey"},
		{ID: "wake", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostLoopWake, Visibility: api.MessageVisibilityInternal},
	}
	wake := promptinput.Input{TurnKind: turnkind.HostSignal, HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake}}
	request := workflowfacts.ResolvedWorkflowRequest{OpeningMessageID: "slash", Text: "Review the project against its threat model."}
	opening, text, ok := mgr.Coordinator.Loading.Request(t.Context(), wake, history, "", request)
	if !ok || opening != "slash" || text != request.Text {
		t.Fatalf("parked request = %q %q %v, want a decision for the run's resolved request", opening, text, ok)
	}
	request.Text = ""
	if _, text, ok := mgr.Coordinator.Loading.Request(t.Context(), wake, history, "", request); !ok || text != "/security-survey" {
		t.Fatalf("without a resolved request = %q %v, want the message's own instruction", text, ok)
	}
}

func TestTurnRequestKeepsADecidedRequestAcrossHostTurns(t *testing.T) {
	st := storetest.New(t, "project-1")
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "project-1")
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "persist opening message", st.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{ID: "u1", Role: api.MessageRoleUser, Content: "inspect the logs"}))
	_, err = st.Turns.PutTurnLoadReceipt(t.Context(), store.TurnLoadReceipt{SessionID: sess.ID, OpeningMessageID: "u1", Trigger: store.TurnLoadTriggerTurn})
	testutil.FailErr(t, "put receipt", err)
	history := []api.Message{{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "add a flag"}}
	wake := promptinput.Input{TurnKind: turnkind.HostSignal, HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake}}
	if _, _, ok := mgr.Coordinator.Loading.Request(t.Context(), wake, history, "", workflowfacts.ResolvedWorkflowRequest{}); ok {
		t.Fatal("a host turn re-decided a request that already has a decision")
	}
}

func TestResolvedWorkflowRequestDoesNotReplaceWorkerAssignment(t *testing.T) {
	st := storetest.New(t, "project-1")
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	var asked []string
	mgr.SetWorkflowDomains(workflowDomainFixture(requestWorkflowView{request: workflowfacts.ResolvedWorkflowRequest{Text: "run request"}, asked: &asked}))
	root, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "project-1")
	testutil.FailErr(t, "create root", err)
	worker, err := st.Sessions.CreateChild(t.Context(), root, api.SpawnChildRequest{AgentType: "security-reviewer"})
	testutil.FailErr(t, "create worker", err)
	if request, err := mgr.Coordinator.Loading.ResolvedRequest(t.Context(), worker); err != nil || request.Text != "" {
		t.Fatalf("worker inherited coordinator request %+v (%v)", request, err)
	}
	if len(asked) != 0 {
		t.Fatalf("worker consulted workflow request: %v", asked)
	}
	if request, err := mgr.Coordinator.Loading.ResolvedRequest(t.Context(), root); err != nil || request.Text != "run request" {
		t.Fatalf("root request = %+v (%v)", request, err)
	}
	if len(asked) != 1 || asked[0] != root.ID {
		t.Fatalf("request sessions = %v", asked)
	}
}

func TestTurnRequestNeedsNoWorkflow(t *testing.T) {
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	resolved, err := mgr.Coordinator.Loading.ResolvedRequest(t.Context(), &api.Session{ID: "s1"})
	testutil.FailErr(t, "resolve request", err)
	opening, text, ok := mgr.Coordinator.Loading.Request(t.Context(), promptinput.Input{TurnKind: turnkind.User, Text: "inspect the logs"}, nil, "u1", resolved)
	if !ok || opening != "u1" || text != "inspect the logs" {
		t.Fatalf("request without workflow = %q %q %v", opening, text, ok)
	}
}

func TestTurnOptimizationRunsWithoutWorkflowOptIn(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		st := storetest.New(t, "project-1")
		mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
		sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "project-1")
		testutil.FailErr(t, "create session", err)
		testutil.FailErr(t, "persist opening message", st.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{ID: "u1", Role: api.MessageRoleUser, Content: "inspect the logs"}))
		engine := &decidetest.Fake{Unavailable: unavailable}
		mgr.Coordinator.Loading.SetDecider(engine)
		mgr.Coordinator.Loading.SetLedger(turnload.NewLedger())
		mgr.Coordinator.Loading.SetPolicy(func() toolpolicy.Engine { return loadablePolicy{tools: noFolderLoadable(t)} })
		decision, beginErr := mgr.Coordinator.Loading.Begin(t.Context(), sess, promptinput.Input{TurnKind: turnkind.User, Text: "inspect the logs"}, nil, nil, "implement_investigate", "coordinator", "u1")
		testutil.FailErr(t, "begin turn loading", beginErr)
		if decision == nil {
			t.Fatal("ordinary turn skipped optimization without a workflow declaration")
		}
		mgr.Coordinator.Loading.Finish(t.Context(), sess, sess.ID, tools.ToolContext{}, decision)
		receipt, found, readErr := st.Turns.LatestTurnLoadReceipt(t.Context(), sess.ID)
		testutil.FailErr(t, "read turn decision", readErr)
		if !found {
			t.Fatal("decision receipt missing")
		}
		if unavailable {
			if !receipt.Abstained || len(engine.Decisions) != 0 {
				t.Fatal("unavailable engine was consulted")
			}
		} else if len(engine.Decisions) == 0 {
			t.Fatal("available engine was not consulted")
		}

		loading := mgr.Coordinator.Loading
		standing, found := loading.RecordedStanding(t.Context(), sess.ID)
		if !found {
			t.Fatal("opening missing after commit")
		}
		fresh := turnload.NewLedger()
		fresh.Restore(sess.ID, standing, nil)
		loading.SetLedger(fresh)
		next := &decidetest.Fake{}
		loading.SetDecider(next)
		input := promptinput.Input{Text: "inspect the logs"}
		if got, err := loading.Begin(t.Context(), sess, input, nil, nil, "implement_investigate", "coordinator", "u1"); err != nil || got != nil || len(next.Decisions) != 0 || fresh.TurnMessageID(sess.ID) != "u1" {
			t.Fatalf("durable replay reranked, lost its opening, or errored: got=%v err=%v", got, err)
		}
		testutil.FailErr(t, "persist next instruction", st.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{ID: "u2", Role: api.MessageRoleUser, Content: input.Text}))
		if got, err := loading.Begin(t.Context(), sess, input, nil, nil, "implement_investigate", "coordinator", "u2"); err != nil || got == nil || len(next.Decisions) == 0 || fresh.TurnMessageID(sess.ID) != "u2" {
			t.Fatalf("same text under a new opening lost its decision or errored: got=%v err=%v", got, err)
		}
	}
}

// noFolderLoadable returns deferred tools for an investigate frame with no roots.
func noFolderLoadable(t *testing.T) []string {
	t.Helper()
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_investigate"}, 0)
	testutil.FailErr(t, "compile investigate surface", err)
	names := plan.DeferredNames()
	if len(names) == 0 {
		t.Fatal("the investigate surface loads nothing without a folder")
	}
	return names
}

// loadablePolicy permits the named tools, each offered as a deferred schema.
type loadablePolicy struct{ tools []string }

func (p loadablePolicy) ListForPrompt(context.Context, *api.Session, string) ([]tools.ToolMeta, error) {
	out := make([]tools.ToolMeta, 0, len(p.tools))
	for _, name := range p.tools {
		out = append(out, tools.ToolMeta{Name: name, Description: name, Deferred: true})
	}
	return out, nil
}

func (loadablePolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

func TestTurnOptimizationFailureClearsTheStaleSkill(t *testing.T) {
	st := storetest.New(t, "project-1")
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "project-1")
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "persist opening message", st.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{ID: "u1", Role: api.MessageRoleUser, Content: "inspect the logs"}))
	mgr.Coordinator.Loading.SetDecider(&decidetest.Fake{Err: errors.New("engine failed")})
	ledger := turnload.NewLedger()
	ledger.Restore(sess.ID, turnload.Standing{Skill: &turnload.SkillPreload{Name: "old", Body: "old"}}, nil)
	mgr.Coordinator.Loading.SetLedger(ledger)
	mgr.Coordinator.Nudges.SetLedger(ledger)
	decision, beginErr := mgr.Coordinator.Loading.Begin(t.Context(), sess, promptinput.Input{TurnKind: turnkind.User, Text: "inspect the logs"}, nil, nil, "implement_investigate", "coordinator", "u1")
	testutil.FailErr(t, "begin turn loading", beginErr)
	if decision == nil {
		t.Fatal("failed engine skipped decision receipt")
	}
	mgr.Coordinator.Loading.Finish(t.Context(), sess, sess.ID, tools.ToolContext{}, decision)
	receipt, found, err := st.Turns.LatestTurnLoadReceipt(t.Context(), sess.ID)
	testutil.FailErr(t, "read failed decision", err)
	if !found || !receipt.Abstained || ledger.Preload(sess.ID) != nil {
		t.Fatalf("failed decision left stale prompt selection: %+v", decision)
	}
}

func TestWorkflowStartDecisionUsesItsBoundRequestOnce(t *testing.T) {
	st := storetest.New(t, "project-1")
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, "project-1")
	testutil.FailErr(t, "create session", err)
	request := workflowfacts.ResolvedWorkflowRequest{RunID: "new-run", OpeningMessageID: "start", Text: "Review the project security."}
	wake := promptinput.Input{TurnKind: turnkind.HostSignal, HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake}}
	history := []api.Message{
		{ID: "old-user", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, WorkflowRunID: "old-run", Content: "Unrelated earlier work"},
		{ID: "start", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, WorkflowRunID: "new-run", Kind: api.MessageKindWorkflowBoundary},
	}
	for _, messages := range [][]api.Message{history, history[:1], nil} {
		opening, text, ok := mgr.Coordinator.Loading.Request(t.Context(), wake, messages, "", request)
		if !ok || opening != "start" || text != request.Text {
			t.Fatalf("workflow start = %q %q %v", opening, text, ok)
		}
	}
	testdbseed.InsertSessionWorkflowRun(t, st.DB(), "old-run", sess.ID, "complete")
	testdbseed.InsertSessionWorkflowRun(t, st.DB(), "new-run", sess.ID, "running")
	testutil.FailErr(t, "persist workflow opening", st.Transcript.AppendMessages(t.Context(), sess.ID, history...))
	_, err = st.Turns.PutTurnLoadReceipt(t.Context(), store.TurnLoadReceipt{SessionID: sess.ID, OpeningMessageID: "start", Trigger: store.TurnLoadTriggerTurn})
	testutil.FailErr(t, "record start decision", err)
	if _, _, ok := mgr.Coordinator.Loading.Request(t.Context(), wake, history, "", request); ok {
		t.Fatal("workflow continuation repeated its start decision")
	}
	history = append(history, api.Message{ID: "follow-up", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, WorkflowRunID: "new-run", Content: "Focus on authentication"})
	opening, text, ok := mgr.Coordinator.Loading.Request(t.Context(), wake, history, "", request)
	if !ok || opening != "follow-up" || text != "Focus on authentication" {
		t.Fatalf("follow-up = %q %q %v", opening, text, ok)
	}
}

const evidenceBoundarySecret = "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"

// evidenceScreenRedactor stands in for the durable secret screen.
func evidenceScreenRedactor(_ context.Context, msg api.Message) (api.Message, bool) {
	out := msg
	out.Content = strings.ReplaceAll(msg.Content, evidenceBoundarySecret, "{{paintedwolf-secret:ci_token}}")
	return out, out.Content != msg.Content
}

// evidenceFileBytes reads every verify evidence row this project wrote.
func evidenceFileBytes(t *testing.T, m *Host, sess *api.Session) []byte {
	t.Helper()
	root := m.Verification.EvidenceRootFor(sess)
	if strings.TrimSpace(root) == "" {
		t.Fatal("evidence root is unset")
	}
	var all []byte
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return walkErr
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		all = append(all, data...)
		return nil
	})
	testutil.FailErr(t, "walk evidence dir", err)
	if len(all) == 0 {
		t.Fatal("no evidence rows were written")
	}
	return all
}

func TestSourceRunEvidenceIsScreenedBeforeItIsPersisted(t *testing.T) {
	mgr, sess, _, _ := verifyGateHarness(t, "")
	mgr.Runner.Transcript.SetRedactor(evidenceScreenRedactor)
	recordVerify(t, mgr, sess, "deploy --token "+evidenceBoundarySecret, 0)

	rows := evidenceFileBytes(t, mgr, sess)
	exposure.Absent(t, string(rows), evidenceBoundarySecret)
	if !strings.Contains(string(rows), "{{paintedwolf-secret:ci_token}}") {
		t.Fatalf("evidence row did not keep the reference-bearing command: %s", rows)
	}
}

func TestScreenedEvidenceStillMatchesTheDeclaredCommand(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "make test")
	mgr.Runner.Transcript.SetRedactor(evidenceScreenRedactor)
	recordVerify(t, mgr, sess, "make test", 0)

	passed, _, _, _ := mgr.Verification.GateState(context.Background(), sess, workSince(history))
	if !passed {
		t.Fatal("declared verify command no longer satisfies the gate after screening")
	}
}

func TestWaitResumeAcquiresItsOwnDispatchLane(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		name := "pending"
		if canceled {
			name = "interrupted"
		}
		t.Run(name, func(t *testing.T) {
			manager, sessions := newReceiptTestManager(t)
			session := newReceiptTestSession(t, manager, sessions)
			ctx, release := manager.Submissions.LockDispatch(t.Context(), session.ID)
			defer func() { release() }()
			started := make(chan struct{})
			admitted := make(chan struct{}, 1)
			finished := make(chan error, 1)
			leaseID := uuid.NewString()
			pending := true
			go func() {
				close(started)
				_, err := manager.Submissions.WaitResume(context.WithoutCancel(ctx), session.ID, loopwake.WaitDelivery{
					LeaseID: leaseID, Condition: awaitstore.Condition{Kind: "timer", Outcome: "timed_out"},
					Pending: func() bool { return pending }, Admitted: func() error { admitted <- struct{}{}; return nil },
				})
				finished <- err
			}()
			<-started
			runtime.Gosched()
			select {
			case <-admitted:
				t.Error("wait delivery inherited another execution's dispatch ownership")
			default:
			}
			pending = !canceled
			release()
			release = func() {}
			select {
			case err := <-finished:
				testutil.FailErr(t, "deliver wait after dispatch release", err)
			case <-t.Context().Done():
				t.Fatal("wait delivery did not acquire the released lane")
			}
			ids := sessions.admitted()
			if canceled && len(ids) != 0 {
				t.Fatalf("interrupted wait admitted receipts: %v", ids)
			}
			if !canceled && (len(ids) != 1 || ids[0] != leaseID) {
				t.Fatalf("wait admission identities = %v", ids)
			}
		})
	}
}

func TestConsumedStartupWakeKeepsWaitingUserTurnBusy(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	client := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "unexpected follow-up"}}}))
	mgr := NewHost(sessionStore, Models{Client: client, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "start visible turn", sessionStore.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	loopWorkflowFixture1 := &settlementWorkflowSource{active: &api.WorkflowRun{
		ID: "run", Revision: 5, Status: api.WorkflowRunStatusRunning, CurrentPhase: "work",
	}}
	mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: loopWorkflowFixture1, Approvals: loopWorkflowFixture1, Obligations: loopWorkflowFixture1})
	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	t.Cleanup(func() { loop.ForgetSession(context.Background(), sess.ID) })
	finish := loop.Admission.BeginPromptExecution(ctx, sess.ID)
	observe := mgr.Runner.Coordinator.PromptLoop().Context.Deps.ObservePrompt(t.Context(), sess.ID)
	loop.Nudges.Nudge(ctx, sess.ID, anchor.PhaseAdvanced, "", "", anchor.Envelope{})
	observe(inject.CoordinatorTurnFrame{WorkflowRevision: 5, RunContext: api.CoordinatorRunContext{RunID: "run"}})
	loop.Waits.EnterSleep(ctx, sess.ID, time.Now().Add(time.Hour), "command", []loopwake.WaitTrigger{loopwake.WaitTriggerTimer, loopwake.WaitTriggerProcessDone}, []string{"process"}, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	loop.Waits.MarkWaitCalled(sess.ID)
	testutil.FailErr(t, "finish parked prompt", mgr.Runner.Settlement.Finish(ctx, sess.ID, false, false, ""))
	finish()
	loop.Turns.WaitForAsyncTurns(t.Context())
	testutil.FailErr(t, "settle drained wakes", mgr.Runner.Settlement.Drain(ctx, sess.ID))
	current, err := sessionStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read waiting session", err)
	if current.Status != api.SessionStatusBusy || !loop.Waits.IsSleeping(sess.ID) || len(client.AllRequests()) != 0 {
		t.Fatalf("status=%s sleeping=%v prompts=%d", current.Status, loop.Waits.IsSleeping(sess.ID), len(client.AllRequests()))
	}
}
