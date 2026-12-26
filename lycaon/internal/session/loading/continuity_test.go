package loading

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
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
		"answer_decision", "ask_user", "command", "command_output", "command_stop",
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
	surf, _, _ := svc.turnToolSets(t.Context(), sess, "coordinator", "implement_investigate", 1)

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
	invSurf, _, _ := svc.turnToolSets(t.Context(), sess, "coordinator", "implement_investigate", 1)
	svc.Ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        invSurf.Immediate,
		Loadable:         invSurf.Loadable,
		Authorized:       invSurf.Authorized,
		Identities:       invSurf.Identities,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{Tools: map[string]float64{"secret_generate": 0.9}})
	svc.Ledger.Activate(sess.ID, []string{"instruct_worker", "worker_history", "wait", "web_search"}, "manage workers and docs")

	// Continuation on implement_overlay_promote writes a visibility receipt with standing intact.
	promSurf, _, _ := svc.turnToolSets(t.Context(), sess, "coordinator", "implement_overlay_promote", 1)
	svc.reconcileVisibility(t.Context(), sess, "u1", "implement_overlay_promote", promSurf, "")
	if len(repo.receipts) != 1 || repo.receipts[0].Trigger != store.TurnLoadTriggerVisibility {
		t.Fatalf("expected one visibility receipt, got %+v", repo.receipts)
	}

	// Continuation on implement_park (closed floor, no discovery).
	parkSurf, _, _ := svc.turnToolSets(t.Context(), sess, "coordinator", "implement_park", 1)
	svc.reconcileVisibility(t.Context(), sess, "u1", "implement_park", parkSurf, "")
	if len(svc.Ledger.Active(sess.ID)) != 0 {
		t.Fatalf("park must have no active deferred tools: %v", svc.Ledger.Active(sess.ID))
	}

	// Restart from the park visibility receipt and return to implement_investigate.
	var recorded turnload.Standing
	testutil.FailErr(t, "decode park standing", json.Unmarshal([]byte(repo.receipts[len(repo.receipts)-1].Standing), &recorded))
	restarted := turnload.NewLedger()
	restarted.Restore(sess.ID, recorded, nil)
	svc.Ledger = restarted

	svc.reconcileVisibility(t.Context(), sess, "u1", "implement_investigate", invSurf, "")
	active := svc.Ledger.Active(sess.ID)
	for _, want := range []string{"instruct_worker", "worker_history", "wait", "web_search"} {
		if !active[want] {
			t.Fatalf("requested tool %s missing after investigate->promote->park->restart->investigate: active=%v", want, active)
		}
	}
	if active["promote_overlay"] {
		t.Fatalf("floor-only promote_overlay leaked into active: %v", active)
	}

	// Observe/vet surface: web_search and instruct_worker are loadable; secret_generate is absent.
	obsSurf, _, _ := svc.turnToolSets(t.Context(), sess, "coordinator", "observe_investigate", 1)
	svc.reconcileVisibility(t.Context(), sess, "u1", "observe_investigate", obsSurf, "")
	obsActive := svc.Ledger.Active(sess.ID)
	if !obsActive["instruct_worker"] || !obsActive["web_search"] {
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
	invSurf, _, _ := svc.turnToolSets(t.Context(), sess, "coordinator", "implement_investigate", 1)
	svc.Ledger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        invSurf.Immediate,
		Loadable:         invSurf.Loadable,
		Authorized:       invSurf.Authorized,
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{})
	svc.Ledger.Activate(sess.ID, []string{"instruct_worker", "web_search"}, "continue work")

	// Undecided turn on implement_park preserves standing, then returning to investigate restores active.
	parkSurf, _, _ := svc.turnToolSets(t.Context(), sess, "coordinator", "implement_park", 1)
	svc.beginUndecidedTurn(t.Context(), sess, "u1", parkSurf)
	if len(svc.Ledger.Active(sess.ID)) != 0 {
		t.Fatalf("park undecided active = %v, want empty", svc.Ledger.Active(sess.ID))
	}
	svc.beginUndecidedTurn(t.Context(), sess, "u1", invSurf)
	if !svc.Ledger.Active(sess.ID)["instruct_worker"] || !svc.Ledger.Active(sess.ID)["web_search"] {
		t.Fatalf("investigate undecided lost requested tools: %v", svc.Ledger.Active(sess.ID))
	}

	// Ensure Request/Begin helper compiles cleanly with promptinput.
	_ = promptinput.Input{}
}

type failingProjectReader struct{ err error }

func (f failingProjectReader) Get(context.Context, string) (*project.Project, error) {
	return nil, f.err
}

func TestBeginPropagatesRootCountAndContextErrors(t *testing.T) {
	t.Parallel()
	readErr := errors.New("project store read failed")
	ws := sessionscope.New(nil)
	ws.SetProjects(failingProjectReader{err: readErr})
	svc := &Service{
		Ledger:    turnload.NewLedger(),
		Workspace: ws,
		policy:    func() toolpolicy.Engine { return staticPolicy{metas: allCoordinatorTestMetas()} },
	}
	sess := &api.Session{ID: "s-err", ProjectID: "proj-1"}

	// Cancelled context propagates instead of silently returning nil.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.Begin(cancelled, sess, promptinput.Input{Text: "hello"}, nil, nil, "implement_investigate", "coordinator", "u1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Begin err = %v, want context.Canceled", err)
	}

	// Unreadable project propagates root read error instead of treating rootCount as 0.
	if _, err := svc.Begin(t.Context(), sess, promptinput.Input{Text: "hello"}, nil, nil, "implement_investigate", "coordinator", "u1"); !errors.Is(err, readErr) {
		t.Fatalf("unreadable project Begin err = %v, want %v", err, readErr)
	}

	// Worker child without a resolvable worker task enters an undecided turn cleanly.
	workerSess := &api.Session{ID: "w-1", ParentSessionID: "parent-1"}
	got, err := svc.Begin(t.Context(), workerSess, promptinput.Input{Text: "do work"}, nil, nil, "implement_investigate", "implementer", "")
	if err != nil || got != nil {
		t.Fatalf("worker undecided Begin = (%v, %v), want (nil, nil)", got, err)
	}
}

type staticProjectReader struct{ proj *project.Project }

func (s staticProjectReader) Get(context.Context, string) (*project.Project, error) {
	return s.proj, nil
}

type rootCountCapturingPolicy struct {
	sawRootCount int
	sawPresent   bool
}

func (p *rootCountCapturingPolicy) ListForPrompt(ctx context.Context, _ *api.Session, _ string) ([]tools.ToolMeta, error) {
	p.sawRootCount, p.sawPresent = toolpolicy.ProjectRootCountFromContext(ctx)
	return []tools.ToolMeta{{Name: "read", Description: "read file"}}, nil
}

func (*rootCountCapturingPolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

func TestToolEventUsesAttachedRootCountForRestrictedFolder(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", "")
	facts := rootfacts.Install(t)
	protected := facts.Protected()
	if len(protected) == 0 {
		t.Fatal("rootfacts.Install returned no protected root")
	}
	ws := sessionscope.New(nil)
	ws.SetProjects(staticProjectReader{proj: &project.Project{
		ID:    "proj-restricted",
		Roots: []project.Root{{ID: "r1", Label: "protected", Path: protected[0].Path, IsPrimary: true}},
	}})
	sess := &api.Session{ID: "s-restricted", ProjectID: "proj-restricted"}

	paths, err := ws.Paths(t.Context(), sess)
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if len(paths) != 0 {
		t.Fatalf("restricted folder Paths = %v, want empty", paths)
	}
	rootCount, err := ws.RootCount(t.Context(), sess)
	if err != nil || rootCount != 1 {
		t.Fatalf("RootCount = (%d, %v), want (1, nil)", rootCount, err)
	}

	capPolicy := &rootCountCapturingPolicy{}
	svc := &Service{
		Ledger:    turnload.NewLedger(),
		Workspace: ws,
		policy:    func() toolpolicy.Engine { return capPolicy },
	}
	desc, err := svc.toolDescription(t.Context(), sess, "coordinator", "implement_investigate", "read", rootCount)
	if err != nil || desc != "read file" {
		t.Fatalf("toolDescription = (%q, %v), want (\"read file\", nil)", desc, err)
	}
	if !capPolicy.sawPresent || capPolicy.sawRootCount != 1 {
		t.Fatalf("toolDescription bound rootCount = (%d, %v), want (1, true)", capPolicy.sawRootCount, capPolicy.sawPresent)
	}
}
