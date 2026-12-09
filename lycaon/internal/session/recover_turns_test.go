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
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
	for {
		select {
		case envelope, ok := <-ch:
			if !ok {
				t.Fatal("event stream closed before a session idle event")
			}
			raw, err := json.Marshal(envelope.Data)
			testutil.FailErr(t, "marshal envelope data", err)
			var ev api.SessionEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			if ev.Status != api.SessionStatusIdle {
				continue
			}
			return ev.IdleDisposition
		case <-t.Context().Done():
			t.Fatal("no session idle event published")
			return ""
		}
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
	broker := &ListenCheckpointBroker{}
	card, err := broker.buildListenCard(t.Context(), tools.LocalListenAsk{
		Command: "docker compose up", ToolName: "command", ProjectDir: "/tmp/proj",
		Ports: []uint16{3000},
	}, "child", "root", []uint16{3000})
	if err != nil {
		t.Fatalf("buildListenCard: %v", err)
	}
	assertStandardPortRungs(t, card.Plan, hitl.ApprovalSubjectLocalListen)
}

func TestLoopbackPlanOffersStandardRungs(t *testing.T) {
	t.Parallel()
	broker := &LoopbackCheckpointBroker{}
	card, err := broker.buildCard(t.Context(), tools.LoopbackConnectAsk{
		Command: "curl localhost:8123", ToolName: "command", ProjectDir: "/tmp/proj",
		Ports: []uint16{8123},
	}, "root", "root", []uint16{8123})
	testutil.FailErr(t, "buildCard", err)
	assertStandardPortRungs(t, card.Plan, hitl.ApprovalSubjectLoopbackConnect)
}

func assertStandardPortRungs(t *testing.T, plan *hitl.ApprovalPlan, kind hitl.ApprovalSubjectKind) {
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
	if _, ok := seen[hitl.ApprovalRungOnce]; !ok {
		t.Fatal("missing Allow once")
	}
	if _, ok := seen[hitl.ApprovalRungDay]; !ok {
		t.Fatal("missing Allow for 1 day")
	}
	if _, ok := seen[hitl.ApprovalRungChat]; !ok {
		t.Fatal("missing Allow for this chat")
	}
	// Local-network authority ends with the chat: the durable slot is present,
	// disabled, and says so.
	if project, ok := seen[hitl.ApprovalRungProject]; !ok || !project.Disabled || project.Note != hitl.NoteEndsWithChat {
		t.Fatalf("durable slot = %+v, want disabled with the ends-with-chat note", project)
	}
	if plan.RecommendedOptionID != seen[hitl.ApprovalRungChat].ID {
		t.Fatalf("face = %q, want the chat lease %q", plan.RecommendedOptionID, seen[hitl.ApprovalRungChat].ID)
	}
	for _, rung := range []hitl.ApprovalOptionRung{hitl.ApprovalRungDay, hitl.ApprovalRungChat} {
		option := seen[rung]
		for _, delta := range option.Authority {
			if len(delta.ListenPorts) != 0 || len(delta.ConnectPorts) != 0 {
				t.Fatalf("%s lease is port-narrowed: listen=%v connect=%v", rung, delta.ListenPorts, delta.ConnectPorts)
			}
		}
	}
}

func TestLocalNetworkPlanContinuesBothAxes(t *testing.T) {
	t.Parallel()
	broker := &LocalNetworkCheckpointBroker{}
	card, err := broker.buildCard(t.Context(), tools.LocalNetworkAsk{
		Command: "node server.js", ToolName: "command", ProjectDir: "/tmp/proj",
		ListenPorts: []uint16{3000}, ConnectPorts: []uint16{3000},
	}, "root", "root")
	testutil.FailErr(t, "buildCard", err)
	if card.Decision == nil || card.Decision.Primary != api.GateCapabilityWidening {
		t.Fatalf("primary = %v, want capability_widening", card.Decision)
	}
	plan := card.Plan
	assertStandardPortRungs(t, plan, hitl.ApprovalSubjectActionSet)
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
	broker := &ListenCheckpointBroker{}
	card, err := broker.buildListenCard(t.Context(), tools.LocalListenAsk{ProjectDir: "/tmp/proj", Ports: []uint16{3000}}, "child", "root", []uint16{3000})
	testutil.FailErr(t, "build listen card", err)
	if card.Action.Scope.RootSessionID != "root" || card.Action.ChatSession() != "root" || card.Action.Scope.SessionID != "child" {
		t.Fatalf("action sessions = root %q chat %q child %q", card.Action.Scope.RootSessionID, card.Action.ChatSession(), card.Action.Scope.SessionID)
	}
	for _, option := range card.Plan.Options {
		for _, delta := range option.Authority {
			if delta.Kind == hitl.AuthorityLocalListenChat && delta.ChatSession() != "root" {
				t.Fatalf("chat authority session = %q, want root", delta.ChatSession())
			}
		}
	}
}

func TestListenDayGrantExpires(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewSandboxPortGrantRuntime()
	past := time.Now().UTC().Add(-time.Second)
	rt.GrantChat("chat", []uint16{8000}, "grant_day", "cp1", &past)
	if granted, _ := rt.SessionPorts("chat"); granted {
		t.Fatal("expired day grant still authorizes")
	}
	future := time.Now().UTC().Add(time.Hour)
	rt.GrantChat("chat", []uint16{8000}, "grant_live", "cp2", &future)
	granted, ports := rt.SessionPorts("chat")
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
