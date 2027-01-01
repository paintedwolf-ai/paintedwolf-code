package loading

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type staticPolicy struct {
	metas []tools.ToolMeta
}

func (p staticPolicy) ListForPrompt(context.Context, *api.Session, string) ([]tools.ToolMeta, error) {
	return p.metas, nil
}

func (p staticPolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

func allCoordinatorTestMetas() []tools.ToolMeta {
	names := []string{
		"answer_decision", "ask_user", "command", "command_output",
		"fetch_url", "instruct_worker", "pack_board", "preview_overlay", "promote_overlay",
		"python", "read_findings", "read_review", "recall", "reject_overlay",
		"request_tools", "secret_generate", "shelve_overlay", "skills_read", "source_history",
		"summarize", "survey_repo", "task", "terminal_open", "update_progress",
		"verify", "wait", "watch", "web_search", "worker_cancel", "worker_history",
	}
	out := make([]tools.ToolMeta, 0, len(names))
	for _, n := range names {
		out = append(out, tools.ToolMeta{Name: n, Description: n})
	}
	return out
}

func TestTurnToolSetsPolicyFiltersFloorAndLoadableTogether(t *testing.T) {
	t.Parallel()
	// Policy omits promote_overlay and instruct_worker (revoked), includes MCP tool with source ID.
	metas := []tools.ToolMeta{
		{Name: "command"},
		{Name: "request_tools"},
		{Name: "web_search"},
		{Name: "fetch_url"},
		{Name: "mcp_docs_search", Source: tools.ToolSourceMCP, SourceID: "docs-srv"},
		{Name: "mcp_always_tool", Source: tools.ToolSourceMCP, SourceID: "always-srv", AlwaysLoad: true},
	}
	svc := &Service{
		policy:           func() toolpolicy.Engine { return staticPolicy{metas: metas} },
		webSearchEnabled: func() bool { return false },
	}
	sess := &api.Session{ID: "s1", WorkspacePath: "/repo"}
	surf := mustToolSets(t, svc, sess, "implement_investigate", 1)

	if !slices.Contains(surf.Immediate, "command") || !slices.Contains(surf.Immediate, "request_tools") || !slices.Contains(surf.Immediate, "mcp_always_tool") {
		t.Fatalf("unexpected immediate set: %v", surf.Immediate)
	}
	if slices.Contains(surf.Immediate, "ask_user") {
		t.Fatalf("unpermitted floor tool ask_user leaked into immediate: %v", surf.Immediate)
	}
	if slices.Contains(surf.Loadable, "web_search") || slices.Contains(surf.Authorized, "web_search") {
		t.Fatalf("disabled web_search leaked into surface: loadable=%v auth=%v", surf.Loadable, surf.Authorized)
	}
	if !slices.Contains(surf.Loadable, "mcp_docs_search") {
		t.Fatalf("deferred MCP missing from loadable: %v", surf.Loadable)
	}
	if surf.Identities["mcp_docs_search"] != "mcp:docs-srv" {
		t.Fatalf("MCP identity = %q, want mcp:docs-srv", surf.Identities["mcp_docs_search"])
	}
}

func TestContinuationAcrossInvestigatePromoteParkPreservesRequestedReceipts(t *testing.T) {
	t.Parallel()
	repo := &decisionReceiptStore{}
	metas := allCoordinatorTestMetas()
	svc := &Service{
		sessionStore:    repo,
		compactionStore: repo,
		turnStore:       repo,
		Ledger:          turnload.NewLedger(),
		policy:          func() toolpolicy.Engine { return staticPolicy{metas: metas} },
		implement: func(context.Context, *api.Session) surface.ImplementSessionState {
			return surface.ImplementSessionState{}
		},
	}
	sess := &api.Session{ID: "session", WorkspacePath: "/repo"}

	// Initial investigate turn (surface compiled from real coordinator-surfaces.yaml).
	invSurf := mustToolSets(t, svc, sess, "implement_investigate", 1)
	svc.Ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        invSurf.Immediate,
		Loadable:         invSurf.Loadable,
		Authorized:       invSurf.Authorized,
		Identities:       invSurf.Identities,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"secret_generate": 0.9}})
	svc.Ledger.Activate(sess.ID, []string{"pack_board", "read_findings", "web_search"}, "read boards and docs")

	// Continuation on implement_overlay_promote writes a visibility receipt with standing intact.
	promSurf := mustToolSets(t, svc, sess, "implement_overlay_promote", 1)
	svc.reconcileVisibility(t.Context(), sess, "u1", "implement_overlay_promote", promSurf, "")
	if len(repo.receipts) != 1 || repo.receipts[0].Trigger != store.TurnLoadTriggerVisibility {
		t.Fatalf("expected one visibility receipt, got %+v", repo.receipts)
	}

	// Continuation on implement_park (closed floor, no discovery).
	parkSurf := mustToolSets(t, svc, sess, "implement_park", 1)
	offered := svc.Ledger.OfferOrder(sess.ID, promSurf.Immediate)
	svc.Ledger.RecordOffered(sess.ID, offered)
	svc.reconcileVisibility(t.Context(), sess, "u1", "implement_park", parkSurf, "")
	if len(svc.Ledger.Active(sess.ID)) != 0 {
		t.Fatalf("park must have no active deferred tools: %v", svc.Ledger.Active(sess.ID))
	}
	if len(repo.receipts) != 2 {
		t.Fatalf("expected park to persist a fresh visibility receipt, got %d receipts", len(repo.receipts))
	}
	parkReceipt := repo.receipts[1]
	if parkReceipt.ID == repo.receipts[0].ID || parkReceipt.Trigger != store.TurnLoadTriggerVisibility ||
		parkReceipt.OpeningMessageID != "u1" || parkReceipt.SurfaceID != "implement_park" {
		t.Fatalf("unexpected park visibility receipt: prev=%+v park=%+v", repo.receipts[0], parkReceipt)
	}

	// Restart from the park visibility receipt and return to implement_investigate.
	var recorded turnload.Standing
	testutil.FailErr(t, "decode park standing", json.Unmarshal([]byte(parkReceipt.Standing), &recorded))
	if len(offered) == 0 || !slices.Equal(recorded.Offered, offered) {
		t.Fatalf("park standing offered = %v, want the order last offered %v", recorded.Offered, offered)
	}
	restarted := turnload.NewLedger()
	restarted.Restore(sess.ID, recorded, nil)
	svc.Ledger = restarted

	svc.reconcileVisibility(t.Context(), sess, "u1", "implement_investigate", invSurf, "")
	active := svc.Ledger.Active(sess.ID)
	for _, want := range []string{"pack_board", "read_findings", "web_search"} {
		if !active[want] {
			t.Fatalf("requested tool %s missing after investigate->promote->park->restart->investigate: active=%v", want, active)
		}
	}
	if active["promote_overlay"] {
		t.Fatalf("floor-only promote_overlay leaked into active: %v", active)
	}

	// Observe/vet surface: web_search and pack_board are loadable; secret_generate is absent.
	obsSurf := mustToolSets(t, svc, sess, "observe_investigate", 1)
	svc.reconcileVisibility(t.Context(), sess, "u1", "observe_investigate", obsSurf, "")
	obsActive := svc.Ledger.Active(sess.ID)
	if !obsActive["pack_board"] || !obsActive["web_search"] {
		t.Fatalf("observe_investigate missing permitted requested tools: %v", obsActive)
	}
	if obsActive["secret_generate"] {
		t.Fatalf("absent secret_generate must not be active on observe_investigate: %v", obsActive)
	}
}

func TestBeginUndecidedTurnPreservesRequestedAcrossFloor(t *testing.T) {
	t.Parallel()
	repo := &decisionReceiptStore{}
	svc := &Service{
		sessionStore: repo,
		turnStore:    repo,
		Ledger:       turnload.NewLedger(),
		policy:       func() toolpolicy.Engine { return staticPolicy{metas: allCoordinatorTestMetas()} },
	}
	sess := &api.Session{ID: "session", WorkspacePath: "/repo"}
	invSurf := mustToolSets(t, svc, sess, "implement_investigate", 1)
	svc.Ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        invSurf.Immediate,
		Loadable:         invSurf.Loadable,
		Authorized:       invSurf.Authorized,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{})
	svc.Ledger.Activate(sess.ID, []string{"pack_board", "web_search"}, "continue work")

	// Undecided turn on implement_park preserves standing, then returning to investigate restores active.
	svc.beginUndecidedTurn(t.Context(), sess, mustToolSets(t, svc, sess, "implement_park", 1), "u1")
	if len(svc.Ledger.Active(sess.ID)) != 0 {
		t.Fatalf("park undecided active = %v, want empty", svc.Ledger.Active(sess.ID))
	}
	svc.beginUndecidedTurn(t.Context(), sess, mustToolSets(t, svc, sess, "implement_investigate", 1), "u1")
	if !svc.Ledger.Active(sess.ID)["pack_board"] || !svc.Ledger.Active(sess.ID)["web_search"] {
		t.Fatalf("investigate undecided lost requested tools: %v", svc.Ledger.Active(sess.ID))
	}
}

func TestCanceledOpeningLeavesCurrentTurnActive(t *testing.T) {
	t.Parallel()
	svc := &Service{Ledger: turnload.NewLedger()}
	sess := &api.Session{ID: "session"}
	svc.Ledger.BeginTurn(sess.ID, turnload.TurnOpening{OpeningMessageID: "u1"}, turnload.Decision{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := svc.Begin(ctx, sess, promptinput.Input{}, nil, nil, "implement_investigate", "coordinator", "u2")
	if !errors.Is(err, context.Canceled) || got != nil || svc.Ledger.TurnMessageID(sess.ID) != "u1" {
		t.Fatalf("canceled opening returned decision %v and error %v with current turn %q", got, err, svc.Ledger.TurnMessageID(sess.ID))
	}
}

func TestWorkerOpeningSharesOneWorkspaceObservationWithSkillSelection(t *testing.T) {
	child := &api.Session{ID: "child", ParentSessionID: "parent", AgentType: "implementer"}
	profile, err := prompts.ToolProfileForAgent(child.AgentType)
	testutil.FailErr(t, "resolve worker profile", err)
	task := &api.WorkerTask{ID: "job", ParentSessionID: child.ParentSessionID, ChildSessionID: child.ID, AgentType: child.AgentType, Brief: "Repair the parser", Prompt: "Repair the parser"}
	svc := &Service{
		Ledger:    turnload.NewLedger(),
		turnStore: &decisionReceiptStore{},
		implement: func(context.Context, *api.Session) surface.ImplementSessionState {
			return surface.ImplementSessionState{}
		},
	}
	svc.Ledger.BeginTurn(child.ID, turnload.TurnOpening{OpeningMessageID: "prior"}, turnload.Decision{})
	assignment := api.Message{
		ID: "opening", WorkerID: task.ID, Kind: api.MessageKindWorkerAssignment,
		Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "assignment",
	}
	begin := func() (*Decision, error) {
		return svc.Begin(t.Context(), child, promptinput.Input{WorkerJobID: task.ID}, []api.Message{assignment}, nil, "", profile, assignment.ID)
	}
	unread := errors.New("worker workspace unavailable")
	failRead := func(context.Context, *api.Session, string) (prompts.HostFacts, error) {
		return prompts.HostFacts{}, unread
	}
	svc.SetHostFacts(failRead)
	if got, err := begin(); !errors.Is(err, unread) || got != nil || svc.Ledger.TurnMessageID(child.ID) != "prior" {
		t.Fatalf("unread workspace returned %v, %v with turn %q", got, err, svc.Ledger.TurnMessageID(child.ID))
	}

	svc.SetHostFacts(testHostFacts)
	jobErr := errors.New("worker job unavailable")
	svc.SetWorkers(requestWorker{err: jobErr})
	if got, err := begin(); !errors.Is(err, jobErr) || got != nil || svc.Ledger.TurnMessageID(child.ID) != "prior" {
		t.Fatalf("unread job returned %v, %v with turn %q", got, err, svc.Ledger.TurnMessageID(child.ID))
	}
	svc.SetWorkers(requestWorker{task: task})
	decision, err := begin()
	testutil.FailErr(t, "open assigned turn", err)
	if decision == nil || decision.state.User != task.Brief || svc.Ledger.TurnMessageID(child.ID) != assignment.ID {
		t.Fatalf("opening did not bind to the worker job: %v", decision)
	}
	svc.SetHostFacts(failRead)
	reader, err := svc.decisionReader(t.Context(), child, profile, decision)
	testutil.FailErr(t, "reuse the opening's workspace for skill selection", err)
	if !reader.Valid() {
		t.Fatal("skill selection lost the worker profile")
	}
}

func mustToolSets(t *testing.T, svc *Service, sess *api.Session, surfaceID string, rootCount int) turnload.Surface {
	t.Helper()
	surf, _, err := svc.turnToolSets(t.Context(), sess, "coordinator", surfaceID, rootCount)
	testutil.FailErr(t, "list the turn's tools", err)
	return surf
}

type unreadPolicy struct {
	toolpolicy.Engine
	err error
}

func (p unreadPolicy) ListForPrompt(context.Context, *api.Session, string) ([]tools.ToolMeta, error) {
	return nil, p.err
}

// A turn whose tools cannot be read decides nothing and leaves what the last
// one loaded as it was.
func TestBeginKeepsTheLedgerWhileToolsAreUnread(t *testing.T) {
	unread := errors.New("store cannot be read")
	ledger := turnload.NewLedger()
	sess := &api.Session{ID: "unread", WorkspacePath: "/repo"}
	ledger.Restore(sess.ID, turnload.Standing{Skill: &turnload.SkillPreload{Name: "kept", Body: "kept"}}, nil)
	svc := &Service{Ledger: ledger, policy: func() toolpolicy.Engine { return unreadPolicy{err: unread} }}
	decision, err := svc.Begin(t.Context(), sess, promptinput.Input{Text: "go"}, nil, nil, "implement_investigate", "coordinator", "u1")
	if decision != nil || !errors.Is(err, unread) || ledger.Preload(sess.ID) == nil || ledger.TurnMessageID(sess.ID) != "" {
		t.Fatalf("unread turn = %+v, %v; preload %+v", decision, err, ledger.Preload(sess.ID))
	}
}

// A tool that has no readable policy text is still observed, without a
// description that could stand for another tool's.
func TestAnUnreadPolicyNamesNoDescription(t *testing.T) {
	sess := &api.Session{ID: "session", WorkspacePath: "/repo"}
	svc := &Service{policy: func() toolpolicy.Engine { return staticPolicy{metas: allCoordinatorTestMetas()} }}
	describe := func() string {
		return svc.toolDescription(t.Context(), sess, "coordinator", "implement_investigate", "command")
	}
	if got := describe(); got != "command" {
		t.Fatalf("description = %q", got)
	}
	svc.policy = func() toolpolicy.Engine { return unreadPolicy{err: errors.New("store cannot be read")} }
	if got := describe(); got != "" {
		t.Fatalf("description from an unread policy = %q", got)
	}
}

// A turn that cannot be opened with a known set of tools opens with none and
// leaves the ledger as it was.
func TestBeginOpensNoTurnWithoutItsTools(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx     context.Context
		surface string
	}{
		"canceled":        {canceled, "implement_investigate"},
		"unknown surface": {t.Context(), "no_such_surface"},
	} {
		svc := &Service{
			Ledger: turnload.NewLedger(),
			policy: func() toolpolicy.Engine { return staticPolicy{metas: allCoordinatorTestMetas()} },
		}
		sess := &api.Session{ID: "session", WorkspacePath: "/repo"}
		decision, err := svc.Begin(tc.ctx, sess, promptinput.Input{Text: "go"}, nil, nil, tc.surface, "coordinator", "u1")
		if decision != nil || err == nil || svc.Ledger.TurnMessageID(sess.ID) != "" {
			t.Errorf("%s: turn = %+v, %v", name, decision, err)
		}
	}
}

// A worker whose assignment is unknown decides nothing, and still keeps every
// tool its policy gives it.
func TestAWorkerWithoutItsAssignmentKeepsItsTools(t *testing.T) {
	repo := &decisionReceiptStore{}
	svc := &Service{
		sessionStore: repo, turnStore: repo,
		Ledger: turnload.NewLedger(),
		policy: func() toolpolicy.Engine {
			return staticPolicy{metas: []tools.ToolMeta{{Name: "read"}, {Name: "web_search", Deferred: true}}}
		},
	}
	sess := &api.Session{ID: "worker", ParentSessionID: "chat", AgentType: "explore", WorkspacePath: "/repo"}
	surf, cards, err := svc.turnToolSets(t.Context(), sess, "explore_readonly", "", 1)
	testutil.FailErr(t, "list the worker's tools", err)
	if !slices.Equal(surf.Immediate, []string{"read"}) || !slices.Equal(surf.Loadable, []string{"web_search"}) || len(cards) != 1 {
		t.Fatalf("worker tools = %+v, cards %+v", surf, cards)
	}
	decision, err := svc.Begin(t.Context(), sess, promptinput.Input{Text: "go", WorkerJobID: "unknown"}, nil, nil, "", "explore_readonly", "u1")
	if decision != nil || err != nil || svc.Ledger.TurnMessageID(sess.ID) != "u1" {
		t.Fatalf("turn = %+v, %v; opening %q", decision, err, svc.Ledger.TurnMessageID(sess.ID))
	}
}
