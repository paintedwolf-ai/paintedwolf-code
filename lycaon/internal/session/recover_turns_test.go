package session

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

func TestRecoverOrphanedTurnsClearsStuckBusy(t *testing.T) {
	ctx := context.Background()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	hub := events.NewMemoryHub()
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetEventPublisher(&events.Publisher{Hub: hub})
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)
	testutil.FailErr(t, "busy", sessionStore.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	ch, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "Subscribe", err)
	t.Cleanup(unsub)

	testutil.FailErr(t, "RecoverOrphanedTurns", mgr.Stops.Recovery.RecoverOrphanedTurns(ctx))
	got, err := sessionStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "Get", err)
	if got.Status != api.SessionStatusIdle {
		t.Fatalf("status = %s want idle", got.Status)
	}

	// Still busy at boot is a host teardown, not a turn failure.
	if got := awaitIdleDisposition(t, ch); got != api.SessionIdleDispositionInterrupted {
		t.Fatalf("recovered disposition = %q, want interrupted", got)
	}
}

func awaitIdleDisposition(t *testing.T, ch <-chan api.EventEnvelope) api.SessionIdleDisposition {
	t.Helper()
	defer testutil.TrackWaitPhase(t, "session idle disposition", testutil.WaitPhaseSessionIdlePublication)()
	disposition, err := readIdleDisposition(t.Context(), ch)
	testutil.FailErr(t, "await idle disposition", err)
	return disposition
}

func readIdleDisposition(ctx context.Context, ch <-chan api.EventEnvelope) (api.SessionIdleDisposition, error) {
	for {
		select {
		case envelope, ok := <-ch:
			if !ok {
				return "", fmt.Errorf("event stream closed before a session idle event")
			}
			raw, err := json.Marshal(envelope.Data)
			if err != nil {
				return "", fmt.Errorf("marshal envelope data: %w", err)
			}
			var ev api.SessionEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			if ev.Status != api.SessionStatusIdle {
				continue
			}
			return ev.IdleDisposition, nil
		case <-ctx.Done():
			return "", fmt.Errorf("no session idle event published: %w", ctx.Err())
		}
	}
}

func TestAwaitIdleDispositionHandlesUnrelatedEventsCloseAndCancel(t *testing.T) {
	marshalEvent := func(v any) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(v)
		testutil.FailErr(t, "marshal fixture event", err)
		return raw
	}
	ch := make(chan api.EventEnvelope, 3)
	ch <- api.EventEnvelope{Data: marshalEvent("unrelated-non-session-payload")}
	ch <- api.EventEnvelope{Data: marshalEvent(api.SessionEvent{Status: api.SessionStatusBusy})}
	ch <- api.EventEnvelope{Data: marshalEvent(api.SessionEvent{
		Status:          api.SessionStatusIdle,
		IdleDisposition: api.SessionIdleDispositionCompleted,
	})}
	if got := awaitIdleDisposition(t, ch); got != api.SessionIdleDispositionCompleted {
		t.Fatalf("disposition = %q, want completed", got)
	}

	closed := make(chan api.EventEnvelope)
	close(closed)
	if _, err := readIdleDisposition(t.Context(), closed); err == nil {
		t.Fatal("expected error on closed event stream")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := readIdleDisposition(ctx, make(chan api.EventEnvelope)); err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

func TestRecoverSettledToolResultsAppendsMissingToolRows(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "recover-turns.db")

	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sqlStore := store.NewSQL(database)
	mgr := NewHost(sqlStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	recorder := invocation.NewSQLRecorder(database)
	mgr.SetInvocationRecorder(recorder)

	sess, err := sqlStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)
	testutil.FailErr(t, "busy", sqlStore.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract is not declared")
	}
	testutil.FailErr(t, "append draft", sqlStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "asst-1", Role: api.MessageRoleAssistant, Kind: api.MessageKindDraft,
		Content:   "working",
		ToolCalls: []api.ToolCall{{ID: "call-cmd", Name: "command"}},
	}))
	_, err = recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID,
		AssistantMessageID: "asst-1", ToolCallID: "call-cmd", ToolName: "command",
		Args: map[string]any{"command": "sleep 600"}, Contract: contract,
	})
	testutil.FailErr(t, "begin receipt", err)

	if _, err := recorder.InterruptRunning(ctx); err != nil {
		testutil.FailErr(t, "interrupt", err)
	}
	testutil.FailErr(t, "RecoverOrphanedTurns", mgr.Stops.Recovery.RecoverOrphanedTurns(ctx))
	testutil.FailErr(t, "RecoverSettledToolResults", mgr.Stops.Recovery.RecoverSettledToolResults(ctx))
	testutil.FailErr(t, "RecoverSettledToolResults replay", mgr.Stops.Recovery.RecoverSettledToolResults(ctx))

	got, err := sqlStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "Get", err)
	if got.Status != api.SessionStatusIdle {
		t.Fatalf("status = %s want idle", got.Status)
	}
	msgs, err := sqlStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	found := 0
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		if msg.ToolResult.ToolCallID == "call-cmd" && msg.ToolResult.Outcome == api.ToolResultOutcomeError {
			found++
			if msg.ToolResult.AssistantMessageID != "asst-1" {
				t.Fatalf("interrupted result lost its assistant identity: %+v", msg.ToolResult)
			}
			if msg.ToolResult.Invocation == nil || msg.ToolResult.Invocation.Status != api.InvocationStatusInterrupted {
				t.Fatalf("interrupted result lost its settled receipt: %+v", msg.ToolResult)
			}
		}
	}
	if found != 1 {
		t.Fatalf("interrupted tool-result count = %d want 1, messages=%+v", found, msgs)
	}
}

type reviewCheckpointRecorder struct {
	sourceledger.Recorder
	inputs []sourceledger.StructuralCheckpointInput
}

func (r *reviewCheckpointRecorder) CreateStructuralCheckpoint(
	_ context.Context,
	in sourceledger.StructuralCheckpointInput,
) (sourceledger.Checkpoint, error) {
	r.inputs = append(r.inputs, in)
	return sourceledger.Checkpoint{
		ProjectID: in.ProjectID, Kind: in.Kind, SessionID: in.SessionID, Turn: in.Turn,
	}, nil
}

func TestReviewCheckpointOnlyOpensForRealUserIntent(t *testing.T) {
	ctx := t.Context()
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessions, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	recorder := &reviewCheckpointRecorder{}
	mgr.SetSourceLedger(recorder, nil, tools.SourceHistory{}, nil, nil, recorder, nil)
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	message := func(id string, origin api.MessageOrigin, visibility api.MessageVisibility, kind api.MessageKind) api.Message {
		return api.Message{
			ID: id, Role: api.MessageRoleUser, Content: id, Origin: origin,
			Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
			Visibility: visibility, Kind: kind, CreatedAt: time.Now().UTC(),
		}
	}
	first := message("user-1", api.MessageOriginUser, api.MessageVisibilityTranscript, "")
	mgr.Runner.Instructions.ReviewCheckpoint(ctx, sess.ID, first)
	testutil.FailErr(t, "append first user turn", sessions.Transcript.AppendMessages(ctx, sess.ID, first))

	hostKick := message("host-kick", api.MessageOriginHost, api.MessageVisibilityInternal, api.MessageKindHostKick)
	mgr.Runner.Instructions.ReviewCheckpoint(ctx, sess.ID, hostKick)
	testutil.FailErr(t, "append host kick", sessions.Transcript.AppendMessages(ctx, sess.ID, hostKick))

	second := message("user-2", api.MessageOriginUser, api.MessageVisibilityTranscript, "")
	mgr.Runner.Instructions.ReviewCheckpoint(ctx, sess.ID, second)
	if len(recorder.inputs) != 2 {
		t.Fatalf("review checkpoints = %d, want one for each of two user turns", len(recorder.inputs))
	}
	if recorder.inputs[0].Turn != 1 || recorder.inputs[1].Turn != 2 {
		t.Fatalf("review checkpoint turns = %d, %d, want 1, 2",
			recorder.inputs[0].Turn, recorder.inputs[1].Turn)
	}
}

func (r *reviewCheckpointRecorder) TurnCheckpoint(context.Context, string, string, int) (sourceledger.Checkpoint, bool, error) {
	return sourceledger.Checkpoint{}, false, nil
}

func TestReviewGuidanceFollowsLiveVerdictGate(t *testing.T) {
	for _, id := range []anchor.ID{anchor.ReviewLoopContinue, anchor.ReviewLoopDecide} {
		for _, pending := range []bool{false, true} {
			for _, staged := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/pending=%v/staged=%v", id, pending, staged), func(t *testing.T) {
					mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
					mgr.SetWorkflowDomains(workflowDomainFixture(verdictPendingView{pending: true}))
					kicks := mgr.Coordinator.Runtime.Kicks()
					review := anchor.InformRender(id)
					other := anchor.InformRender(anchor.ComposeDone)
					kicks.QueueDeferred("review-session", review)
					kicks.QueueDeferred("review-session", other)
					kicks.QueueDeferred("other-session", review)
					if staged {
						if got := kicks.TakePendingKickIDUnless("review-session", nil); got != review {
							t.Fatalf("open review guidance = %q, want %q", got, review)
						}
					}
					mgr.SetWorkflowDomains(workflowDomainFixture(verdictPendingView{pending: pending}))
					want := other
					if pending {
						want = review
					}
					if got := mgr.Coordinator.Guidance.PendingIDs(t.Context(), "review-session"); len(got) == 0 || got[0] != want {
						t.Fatalf("guidance = %v, want %q first for current verdict gate", got, want)
					}
					if got, ok := kicks.PeekPendingKickID("other-session"); !ok || got != review {
						t.Fatalf("another session's guidance changed: %q, %v", got, ok)
					}
				})
			}
		}
	}
}

func TestListenPlanOffersStandardRungs(t *testing.T) {
	t.Parallel()
	broker := &LocalNetworkCheckpointBroker{}
	card, err := broker.buildPortCard(t.Context(), localPortCardInput{
		Command: "docker compose up", ToolName: "command", ProjectID: "proj-1", ProjectDir: "/tmp/proj",
		ListenRequested: true, ListenPorts: []uint16{3000},
	}, "child", "root")
	if err != nil {
		t.Fatalf("buildPortCard: %v", err)
	}
	assertStandardPortRungs(t, card.Plan, hitl.ApprovalSubjectLocalPort, hitl.LocalPort{Port: 3000, Listen: true})
}

func TestLoopbackPlanOffersStandardRungs(t *testing.T) {
	t.Parallel()
	broker := &LocalNetworkCheckpointBroker{}
	card, err := broker.buildPortCard(t.Context(), localPortCardInput{
		Command: "curl localhost:8123", ToolName: "command", ProjectID: "proj-1", ProjectDir: "/tmp/proj",
		ConnectRequested: true, ConnectPorts: []uint16{8123},
	}, "root", "root")
	testutil.FailErr(t, "buildPortCard", err)
	assertStandardPortRungs(t, card.Plan, hitl.ApprovalSubjectLocalPort, hitl.LocalPort{Port: 8123, Connect: true})
}

func assertStandardPortRungs(t *testing.T, plan *hitl.ApprovalPlan, kind hitl.ApprovalSubjectKind, wantPort hitl.LocalPort) {
	t.Helper()
	if plan == nil {
		t.Fatal("plan is nil")
	}
	if plan.Subject.Kind != kind {
		t.Fatalf("subject = %s, want %s", plan.Subject.Kind, kind)
	}
	seen := map[hitl.ApprovalOptionRung]hitl.ApprovalOption{}
	var quietCount int
	for _, option := range plan.Options {
		if option.Kind == hitl.ApprovalOptionQuiet {
			quietCount++
			if !plan.OptionContinues(option) {
				t.Fatalf("quiet %s does not continue %s: %+v", option.Rung, kind, option.Authority)
			}
			continue
		}
		if option.Group != "" {
			continue
		}
		seen[option.Rung] = option
		if !plan.OptionContinues(option) {
			t.Fatalf("%s option does not continue %s: %+v", option.Rung, kind, option.Authority)
		}
	}
	if quietCount != 0 {
		t.Fatalf("quiet options = %d want 0 when chat lease is enabled", quietCount)
	}
	for _, rung := range []hitl.ApprovalOptionRung{hitl.ApprovalRungOnce, hitl.ApprovalRungDay, hitl.ApprovalRungChat, hitl.ApprovalRungProject, hitl.ApprovalRungDevice} {
		if _, ok := seen[rung]; !ok {
			t.Fatalf("missing rung %s", rung)
		}
	}
	if plan.RecommendedOptionID != seen[hitl.ApprovalRungChat].ID {
		t.Fatalf("face = %q, want the chat lease %q", plan.RecommendedOptionID, seen[hitl.ApprovalRungChat].ID)
	}
	for _, rung := range []hitl.ApprovalOptionRung{hitl.ApprovalRungDay, hitl.ApprovalRungChat, hitl.ApprovalRungProject, hitl.ApprovalRungDevice} {
		option := seen[rung]
		if len(option.Authority) != 1 {
			t.Fatalf("%s authority count = %d, want 1", rung, len(option.Authority))
		}
		delta := option.Authority[0]
		if delta.Kind != hitl.AuthorityGrant || delta.Grant == nil || delta.Grant.Predicate.LocalPort == nil {
			t.Fatalf("%s delta = %+v, want grant with local_port", rung, delta)
		}
		if *delta.Grant.Predicate.LocalPort != wantPort {
			t.Fatalf("%s local_port = %+v, want %+v", rung, *delta.Grant.Predicate.LocalPort, wantPort)
		}
	}
}

func TestLocalNetworkPlanContinuesBothAxes(t *testing.T) {
	t.Parallel()
	broker := &LocalNetworkCheckpointBroker{}
	card, err := broker.buildPortCard(t.Context(), localPortCardInput{
		Command: "node server.js", ToolName: "command", ProjectID: "proj-1", ProjectDir: "/tmp/proj",
		ListenRequested: true, ListenPorts: []uint16{3000}, ConnectRequested: true, ConnectPorts: []uint16{3000},
	}, "root", "root")
	testutil.FailErr(t, "buildPortCard", err)
	if card.Decision == nil || card.Decision.Primary != api.GateCapabilityWidening {
		t.Fatalf("primary = %v, want capability_widening", card.Decision)
	}
	plan := card.Plan
	assertStandardPortRungs(t, plan, hitl.ApprovalSubjectLocalPort, hitl.LocalPort{Port: 3000, Listen: true, Connect: true})
	if len(plan.Subject.Targets) != 1 {
		t.Fatalf("combined same-port targets = %d, want 1", len(plan.Subject.Targets))
	}
	for _, option := range plan.Options {
		if option.Kind == hitl.ApprovalOptionQuiet {
			continue
		}
		if !plan.OptionContinues(option) {
			t.Fatalf("%s does not continue both axes: %+v", option.Rung, option.Authority)
		}
	}
}

func TestListenPlanKeepsChatAuthorityOnChildSession(t *testing.T) {
	broker := &LocalNetworkCheckpointBroker{}
	card, err := broker.buildPortCard(t.Context(), localPortCardInput{
		ProjectDir: "/tmp/proj", ListenRequested: true, ListenPorts: []uint16{3000},
	}, "child", "root")
	testutil.FailErr(t, "build listen card", err)
	if card.Action.Scope.RootSessionID != "root" || card.Action.ChatSession() != "root" || card.Action.Scope.SessionID != "child" {
		t.Fatalf("action sessions = root %q chat %q child %q", card.Action.Scope.RootSessionID, card.Action.ChatSession(), card.Action.Scope.SessionID)
	}
	for _, option := range card.Plan.Options {
		for _, delta := range option.Authority {
			if delta.Kind == hitl.AuthorityGrant && delta.Grant != nil && delta.Grant.Scope == hitl.ApprovalGrantScopeChat && delta.Grant.ChatSessionID != "root" {
				t.Fatalf("chat authority session = %q, want root", delta.Grant.ChatSessionID)
			}
		}
	}
}

func TestListenDayGrantExpires(t *testing.T) {
	t.Parallel()
	approvalStore, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	gateStore := settings.NewRuleApprovalGate(approvalStore, settings.Sources{}).(*settings.RuleApprovalGate)
	rt := approvalstate.NewSandboxPortGrantRuntime()
	rt.SetPortGrantsSource(gateStore.PortGrants, approvalstate.PortDirectionListen)

	past := time.Now().UTC().Add(-time.Second)
	_, err = gateStore.ApplyGrant(hitl.ApprovalGrant{
		ID: "grant_day", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8000 (listen)", LocalPort: &hitl.LocalPort{Port: 8000, Listen: true}},
		Title:     hitl.TitleAllowFor1Day, Coverage: "listening on local port 8000", ExpiresAt: &past,
	})
	testutil.FailErr(t, "ApplyGrant expired", err)
	if granted, _ := rt.SessionPortsForProject("chat", ""); granted {
		t.Fatal("expired day grant still authorizes")
	}
	future := time.Now().UTC().Add(time.Hour)
	_, err = gateStore.ApplyGrant(hitl.ApprovalGrant{
		ID: "grant_live", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8000 (listen)", LocalPort: &hitl.LocalPort{Port: 8000, Listen: true}},
		Title:     hitl.TitleAllowFor1Day, Coverage: "listening on local port 8000", ExpiresAt: &future,
	})
	testutil.FailErr(t, "ApplyGrant live", err)
	granted, ports := rt.SessionPortsForProject("chat", "")
	if !granted || len(ports) != 1 || ports[0] != 8000 {
		t.Fatalf("live day grant: granted=%v ports=%v", granted, ports)
	}
}

func TestReconcileToolResultsProjectsSettledRefusals(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "reconcile-refusals.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sqlStore := store.NewSQL(database)
	mgr := NewHost(sqlStore, Models{Limits: settings.DefaultSessionLimits()}, nil)
	recorder := invocation.NewSQLRecorder(database)
	mgr.SetInvocationRecorder(recorder)
	sess, err := sqlStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract is not declared")
	}
	settle := func(assistantID, callID string, draft api.DraftStatus) {
		testutil.FailErr(t, "append call", sqlStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
			ID: assistantID, Role: api.MessageRoleAssistant, DraftStatus: draft,
			ToolCalls: []api.ToolCall{{ID: callID, Name: "command"}},
		}))
		rec, err := recorder.Begin(ctx, invocation.Start{
			ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID,
			AssistantMessageID: assistantID, ToolCallID: callID, ToolName: "command",
			Args: map[string]any{}, Contract: contract,
		})
		testutil.FailErr(t, "begin receipt", err)
		_, err = recorder.Settle(ctx, rec.ID, invocation.Settlement{
			Status: api.InvocationStatusRejected, EvidenceKind: "rejection",
			Failure: &api.InvocationFailure{Code: "TEST_REFUSAL", Class: "policy"},
		})
		testutil.FailErr(t, "settle receipt", err)
	}
	settle("asst-live", "call-live", "")
	settle("asst-withdrawn", "call-withdrawn", api.DraftStatusWithdrawn)
	settle("asst-answered", "call-answered", "")
	testutil.FailErr(t, "append existing result", sqlStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "result-answered", Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call-answered", AssistantMessageID: "asst-answered", Outcome: api.ToolResultOutcomeRejected},
	}))
	testutil.FailErr(t, "append unrelated call", sqlStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "asst-other", Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-other", Name: "command"}},
	}))
	foreign, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID,
		AssistantMessageID: "asst-other", ToolCallID: "call-not-in-message", ToolName: "command",
		Args: map[string]any{}, Contract: contract,
	})
	testutil.FailErr(t, "begin foreign receipt", err)
	_, err = recorder.Settle(ctx, foreign.ID, invocation.Settlement{
		Status: api.InvocationStatusRejected, EvidenceKind: "rejection",
		Failure: &api.InvocationFailure{Code: "TEST_REFUSAL", Class: "policy"},
	})
	testutil.FailErr(t, "settle foreign receipt", err)

	testutil.FailErr(t, "reconcile", mgr.Stops.Recovery.ReconcileToolResults(ctx, sess.ID))
	testutil.FailErr(t, "reconcile replay", mgr.Stops.Recovery.ReconcileToolResults(ctx, sess.ID))

	msgs, err := sqlStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	results := map[string]*api.ToolResult{}
	count := 0
	for _, msg := range msgs {
		if msg.ToolResult != nil {
			count++
			results[msg.ToolResult.ToolCallID] = msg.ToolResult
		}
	}
	if count != 2 || results["call-answered"] == nil {
		t.Fatalf("tool results = %d want the live projection plus the existing result", count)
	}
	got := results["call-live"]
	if got == nil || got.Outcome != api.ToolResultOutcomeRejected || got.AssistantMessageID != "asst-live" {
		t.Fatalf("live call result = %+v", got)
	}
	if got.Invocation == nil || got.Invocation.Failure == nil || got.Invocation.Failure.Code != "TEST_REFUSAL" {
		t.Fatalf("result lost its refusal code: %+v", got.Invocation)
	}
}

type storedCalls struct{ output string }

func (storedCalls) InterruptedChanges(context.Context, string, string, string) (*toolrejection.ToolReject, error) {
	return nil, nil
}

func (c storedCalls) CompletedCall(context.Context, string, api.InvocationReceipt) (execution.CompletedCall, error) {
	return execution.CompletedCall{Output: c.output}, nil
}

// A call that completed before its result was stored gets one: its own output
// where the owner kept it. It is never told as a failure.
func TestRecoveryAnswersACompletedCallOnce(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	for _, output := range []string{"", "the stored output"} {
		for _, boot := range []bool{false, true} {
			t.Run(fmt.Sprintf("stored %t/boot %t", output != "", boot), func(t *testing.T) {
				ctx := t.Context()
				database := testdbfixture.Open(t, "completed-call.db")
				testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
				sqlStore := store.NewSQL(database)
				mgr := NewHost(sqlStore, Models{Limits: settings.DefaultSessionLimits()}, nil)
				recorder := invocation.NewSQLRecorder(database)
				mgr.SetInvocationRecorder(recorder)
				mgr.Stops.Recovery.SetCallRecords(storedCalls{output}, nil)
				sess, err := sqlStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				testutil.FailErr(t, "append call", sqlStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
					ID: "asst", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call", Name: "command"}},
				}))
				contract, _ := toolcontract.Lookup("command")
				rec, err := recorder.Begin(ctx, invocation.Start{
					ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID, AssistantMessageID: "asst",
					ToolCallID: "call", ToolName: "command", Args: map[string]any{}, Contract: contract,
				})
				testutil.FailErr(t, "begin receipt", err)
				_, err = recorder.Settle(ctx, rec.ID, invocation.Settlement{Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: "receipt"})
				testutil.FailErr(t, "settle receipt", err)
				for range 2 {
					if boot {
						err = mgr.Stops.Recovery.RecoverSettledToolResults(ctx)
					} else {
						err = mgr.Stops.Recovery.ReconcileToolResults(ctx, sess.ID)
					}
					testutil.FailErr(t, "restore results", err)
				}
				messages, err := sqlStore.Transcript.GetMessages(ctx, sess.ID)
				testutil.FailErr(t, "read messages", err)
				var results []*api.ToolResult
				for _, msg := range messages {
					if msg.ToolResult != nil {
						results = append(results, msg.ToolResult)
					}
				}
				if len(results) != 1 || results[0].ToolCallID != "call" || results[0].Outcome != api.ToolResultOutcomeCompleted || len(results[0].Codes) != 0 {
					t.Fatalf("results = %+v, want one completed result", results)
				}
				if results[0].FilesChanged != nil || !results[0].MayHaveChangedFiles() {
					t.Fatalf("result = %+v, want the command's file changes unknown", results[0])
				}
				if output != "" && results[0].Content != output {
					t.Fatalf("result = %q, want the stored output", results[0].Content)
				}
			})
		}
	}
}

const packOnlyCode = "ACME_HOUSE_DENIED"

// A refusal code only an installed pack declares survives the receipt store:
// the recovered tool result raises the pack's code, resolved against the
// session's catalog, with the visibility the pack's row declares.
func TestReconcileKeepsAPackOnlyRefusalCode(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "reconcile-pack-code.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sqlStore := store.NewSQL(database)
	mgr := NewHost(sqlStore, Models{Limits: settings.DefaultSessionLimits()}, nil)
	recorder := invocation.NewSQLRecorder(database)
	mgr.SetInvocationRecorder(recorder)
	root := configlayout.FindModuleRoot()
	surfaces, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "surfaces.yaml"))
	testutil.FailErr(t, "surfaces", err)
	stock, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "stock packs", err)
	desired := extpacks.EmptyDesired()
	desired.Packs = []extpacks.DesiredPack{{ID: "acme/house"}}
	boot := extpacks.Resolve(ctx, extpacks.ResolveInput{Packs: append(stock, packWithPolicy(t)), Desired: desired})
	mgr.SetEffectiveCatalogDeps(root, boot, surfaces)
	mgr.Catalog.SetCatalogViewCache(catalogview.NewCache(root, slog.Default()))
	if _, stockCode := policycode.Resolve(packOnlyCode); stockCode {
		t.Fatalf("%s is a stock code; the case needs a pack-only code", packOnlyCode)
	}
	declared, ok := mgr.Catalog.PolicyCode(ctx, "", packOnlyCode)
	if !ok {
		t.Fatalf("the device catalog does not declare %s", packOnlyCode)
	}

	sess, err := sqlStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create", err)
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract is not declared")
	}
	testutil.FailErr(t, "append call", sqlStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "asst", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call", Name: "command"}},
	}))
	rec, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID,
		AssistantMessageID: "asst", ToolCallID: "call", ToolName: "command",
		Args: map[string]any{}, Contract: contract,
	})
	testutil.FailErr(t, "begin receipt", err)
	_, err = recorder.Settle(ctx, rec.ID, invocation.Settlement{
		Status: api.InvocationStatusRejected, EvidenceKind: "rejection",
		Failure: &api.InvocationFailure{Code: declared.String(), Class: "policy"},
	})
	testutil.FailErr(t, "settle receipt", err)

	testutil.FailErr(t, "reconcile", mgr.Stops.Recovery.ReconcileToolResults(ctx, sess.ID))

	msgs, err := sqlStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	var got *api.ToolResult
	for _, msg := range msgs {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "call" {
			got = msg.ToolResult
		}
	}
	if got == nil || got.Outcome != api.ToolResultOutcomeRejected {
		t.Fatalf("recovered result = %+v", got)
	}
	if len(got.Codes) != 1 || got.Codes[0] != packOnlyCode || got.UiVisibility != declared.UIVisibility() {
		t.Fatalf("recovered result raises %v at %s, want %s at %s", got.Codes, got.UiVisibility, packOnlyCode, declared.UIVisibility())
	}
}

func packWithPolicy(t *testing.T) extpacks.PackContent {
	t.Helper()
	packRoot := filepath.Join(t.TempDir(), "acme-house")
	manifest := extpacks.Manifest{
		ID:            "acme/house",
		Name:          "house",
		Compatibility: extpacks.ManifestCompatibility{ExtensionAPI: "^1.0.0"},
		Dependencies:  map[string]extpacks.DependencyRequest{"painted-wolf/platform": {Version: "*"}},
	}
	data, err := yaml.Marshal(manifest)
	testutil.FailErr(t, "marshal manifest", err)
	testutil.FailErr(t, "mkdir policy", os.MkdirAll(filepath.Join(packRoot, "policy"), 0o755))
	testutil.FailErr(t, "write manifest", os.WriteFile(filepath.Join(packRoot, "extension.yaml"), data, 0o644))
	policy := `spec_version: "1.0"
id: ` + packOnlyCode + `
kind: policy
on: tool.rejected
selector: {}
requires_facts: [paintedwolf.rejection_code]
when: paintedwolf.rejection_code == "` + packOnlyCode + `"
effect: block
x-paintedwolf-category: recoverable
message: A house rule refused this call
what: A house rule refused this call.
`
	testutil.FailErr(t, "write policy", os.WriteFile(filepath.Join(packRoot, "policy", packOnlyCode+".yaml"), []byte(policy), 0o644))
	pack, err := extpacks.InventoryPack(extpacks.Pack{ID: manifest.ID, Root: extpacks.OnDisk(packRoot)}, manifest)
	testutil.FailErr(t, "inventory pack", err)
	return pack
}
