package promptloop

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/argdiag"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerPlanPromotesOnlyPermittedResourcesAndActivations(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
				return toolcontract.ResourcePresence{Pages: true, CommandJobs: true, Terminals: true}
			},
		},
	})
	metas := []tools.ToolMeta{{Name: "read"}, {Name: "request_tools"}, {Name: "page_open", Deferred: true}, {Name: "page_act", Deferred: true}, {Name: "page_close", Deferred: true}, {Name: "command_output", Deferred: true}, {Name: "terminal_read", Deferred: true}, {Name: "scan_query", Deferred: true}}
	plan, _ := loop.Context.compileWorkerToolPlan(t.Context(), newOfferSelection(), &api.Session{ID: "worker"}, metas, map[string]bool{"scan_query": true, "git_commit": true})
	for _, name := range []string{"read", "request_tools", "page_act", "page_close", "command_output", "terminal_read", "scan_query"} {
		if !plan.Immediate(name) {
			t.Fatalf("missing eligible tool %s", name)
		}
	}
	if !plan.Deferred("page_open") {
		t.Fatal("resource promoted its opener")
	}
	for _, name := range []string{"git_commit", "workflow_advance", "page_snapshot", "command_stop"} {
		if plan.Addressable(name) {
			t.Fatalf("promoted unavailable tool %s", name)
		}
	}
}

func TestWorkerPlanDoesNotRestoreDisabledResearch(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			ContextSurfaceDeps: ContextSurfaceDeps{
				WebSearchEnabled: func() bool { return false },
			},
		},
	})
	metas := []tools.ToolMeta{{Name: "read"}, {Name: "request_tools"}, {Name: "web_search", Deferred: true}, {Name: "fetch_url", Deferred: true}}
	plan, _ := loop.Context.compileWorkerToolPlan(t.Context(), newOfferSelection(), &api.Session{ID: "worker"}, metas, map[string]bool{"web_search": true, "fetch_url": true})
	if !plan.Immediate("read") || !plan.Immediate("request_tools") || plan.Addressable("web_search") || plan.Addressable("fetch_url") {
		t.Fatalf("disabled research remained reachable: %v", plan.AddressableNames())
	}
}

// TestTaskSpawnAllowlistForTurnNilVsEmpty pins the nil-vs-empty distinction taskSpawnAllowlistForTurn
// carries: nil when the frame has no roster (declared fallback applies), empty non-nil when the
// roster filtered every agent out — the repoKnownEmpty scenario, where nothing is dispatchable.
func TestTaskSpawnAllowlistForTurnNilVsEmpty(t *testing.T) {
	if got := taskSpawnAllowlistForTurn(inject.CoordinatorTurnFrame{}); got != nil {
		t.Fatalf("no roster must yield nil, got %#v", got)
	}

	filtered := inject.CoordinatorTurnFrame{Roster: &inject.AgentRoster{
		Declared: []string{"implementer", "repo-researcher"},
		Excluded: []inject.ExcludedAgent{
			{Name: "implementer", Code: inject.RosterExcludeRepoEmpty},
			{Name: "repo-researcher", Code: inject.RosterExcludeRepoEmpty},
		},
	}}
	got := taskSpawnAllowlistForTurn(filtered)
	if got == nil || len(got) != 0 {
		t.Fatalf("all-excluded roster must yield empty non-nil, got %#v", got)
	}

	populated := inject.CoordinatorTurnFrame{Roster: &inject.AgentRoster{
		Declared:  []string{"implementer"},
		Effective: []string{"implementer"},
	}}
	if got := taskSpawnAllowlistForTurn(populated); len(got) != 1 || got[0] != "implementer" {
		t.Fatalf("effective roster lost: %#v", got)
	}
}

func TestTaskSpawnCommitted(t *testing.T) {
	if !taskSpawnCommitted("task", &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Dispatch: &api.WorkerDispatch{WorkerID: "j"}}, true) {
		t.Fatal("expected committed")
	}
	if taskSpawnCommitted("task", &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted}, true) {
		t.Fatal("expected not committed")
	}
	if taskSpawnCommitted("read", &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Dispatch: &api.WorkerDispatch{WorkerID: "j"}}, true) {
		t.Fatal("expected not committed for read")
	}
}

func TestToolRejectMessageDoesNotInferEnqueuedJobID(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{})
	body := `{"agent_type":"skeptic","job_id":"job-sk","status":"enqueued"}
>>> Worker queued
Code: BANNER_TASK_QUEUED

>>> Tool feedback
Workflow gate blocked at phase adjudicate
Code: WORKFLOW_GATE_BLOCKED`
	msg := loop.Tools.toolRejectMessage("task", "call-1", "asst-1", map[string]any{"agent_type": "skeptic"},
		guidance.NewRefusal("WORKFLOW_GATE_BLOCKED", body))
	if msg.ToolResult == nil {
		t.Fatal("missing tool_result")
	}
	if msg.ToolResult.Dispatch != nil {
		t.Fatalf("dispatch must not be inferred from content: %+v", msg.ToolResult)
	}
	if msg.ToolResult.Outcome != api.ToolResultOutcomeRejected {
		t.Fatalf("outcome = %q want rejected", msg.ToolResult.Outcome)
	}
}

func TestToolSchemaOrderIsStableAcrossCatalogEnumeration(t *testing.T) {
	schema := map[string]any{"type": "object"}
	metas := []tools.ToolMeta{
		{Name: "read", ArgsSchema: schema}, {Name: "command", ArgsSchema: schema},
		{Name: "web_search", ArgsSchema: schema}, {Name: "git_commit", ArgsSchema: schema},
	}
	floor := toolsurface.Compile([]string{"read", "command"}, []string{"web_search", "git_commit"})
	sess := &api.Session{ID: "s"}
	var want string
	for _, enumeration := range [][]int{{0, 1, 2, 3}, {3, 2, 1, 0}, {2, 0, 3, 1}} {
		listed := make([]tools.ToolMeta, 0, len(metas))
		for _, i := range enumeration {
			listed = append(listed, metas[i])
		}
		pc := &promptContext{Deps: ContextDeps{OfferOrder: turnload.NewLedger().OfferOrder}}
		got, err := json.Marshal(pc.orderOffered(sess, trimPromptToolMetas(listed), floor))
		if err != nil {
			t.Fatalf("marshal tool schemas: %v", err)
		}
		if want == "" {
			want = string(got)
		}
		if string(got) != want {
			t.Fatalf("schema order depends on catalog enumeration: %s != %s", got, want)
		}
	}
}

func TestOrderOfferedPreservesRelativeOrderAcrossMembershipChanges(t *testing.T) {
	namesOf := func(metas []tools.ToolMeta) []string {
		out := make([]string, len(metas))
		for i, m := range metas {
			out[i] = m.Name
		}
		return out
	}
	metasFor := func(names ...string) []tools.ToolMeta {
		out := make([]tools.ToolMeta, len(names))
		for i, name := range names {
			out[i] = tools.ToolMeta{Name: name}
		}
		return out
	}

	pc := &promptContext{Deps: ContextDeps{OfferOrder: turnload.NewLedger().OfferOrder}}
	sess := &api.Session{ID: "order-session"}

	// Deterministic first offer: floor sorted alphabetically before joined sorted alphabetically.
	first := pc.orderOffered(sess, metasFor("zeta", "delta", "beta", "alpha"), toolsurface.Compile([]string{"delta", "beta"}, []string{"zeta", "alpha"}))
	if got, want := namesOf(first), []string{"beta", "delta", "alpha", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("first offer = %v, want %v", got, want)
	}

	// Retry with the same set in scrambled input order is idempotent.
	retry := pc.orderOffered(sess, metasFor("alpha", "zeta", "beta", "delta"), toolsurface.Compile([]string{"delta", "beta"}, []string{"zeta", "alpha"}))
	if got, want := namesOf(retry), []string{"beta", "delta", "alpha", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("retry offer = %v, want %v", got, want)
	}

	// Promotion: alpha moves from joined onto the floor, ahead of beta alphabetically,
	// yet keeps its existing position after delta.
	promoted := pc.orderOffered(sess, metasFor("alpha", "beta", "delta", "zeta"), toolsurface.Compile([]string{"alpha", "beta", "delta"}, []string{"zeta"}))
	if got, want := namesOf(promoted), []string{"beta", "delta", "alpha", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("promoted offer = %v, want %v", got, want)
	}

	// Demotion: beta leaves the floor for joined yet keeps its existing position ahead of delta.
	demoted := pc.orderOffered(sess, metasFor("alpha", "beta", "delta", "zeta"), toolsurface.Compile([]string{"alpha", "delta"}, []string{"beta", "zeta"}))
	if got, want := namesOf(demoted), []string{"beta", "delta", "alpha", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("demoted offer = %v, want %v", got, want)
	}

	// Additions: new floor tool (aardvark) and new joined tool (omega) append after survivors.
	added := pc.orderOffered(sess, metasFor("omega", "aardvark", "alpha", "beta", "delta", "zeta"), toolsurface.Compile([]string{"aardvark", "alpha", "delta"}, []string{"beta", "omega", "zeta"}))
	if got, want := namesOf(added), []string{"beta", "delta", "alpha", "zeta", "aardvark", "omega"}; !slices.Equal(got, want) {
		t.Fatalf("added offer = %v, want %v", got, want)
	}

	// Withdrawal: dropping delta and zeta preserves relative order of all remaining survivors.
	withdrawn := pc.orderOffered(sess, metasFor("omega", "aardvark", "alpha", "beta"), toolsurface.Compile([]string{"aardvark", "alpha"}, []string{"beta", "omega"}))
	if got, want := namesOf(withdrawn), []string{"beta", "alpha", "aardvark", "omega"}; !slices.Equal(got, want) {
		t.Fatalf("withdrawn offer = %v, want %v", got, want)
	}

	// Re-addition after withdrawal appends at the end without reordering survivors.
	readded := pc.orderOffered(sess, metasFor("delta", "omega", "aardvark", "alpha", "beta"), toolsurface.Compile([]string{"aardvark", "alpha", "delta"}, []string{"beta", "omega"}))
	if got, want := namesOf(readded), []string{"beta", "alpha", "aardvark", "omega", "delta"}; !slices.Equal(got, want) {
		t.Fatalf("readded offer = %v, want %v", got, want)
	}
}

func TestReviewPhaseOffersItsVerdictSchema(t *testing.T) {
	catalog := map[string]any{"type": "object", "properties": map[string]any{"verdict": map[string]any{"type": "object"}}}
	phase := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{"verdict": map[string]any{
			"type":     "object",
			"required": []any{"verdict"},
			"properties": map[string]any{
				"verdict": map[string]any{"type": "string", "enum": []any{"CLAIMED"}},
			},
		}},
	}
	metas := []tools.ToolMeta{{Name: "submit_verdict", ArgsSchema: catalog}, {Name: "read", ArgsSchema: map[string]any{"type": "object"}}}
	frame := inject.CoordinatorTurnFrame{Runtime: inject.WorkflowRuntimeSnapshot{PhaseExit: &inject.PhaseExitView{SubmitVerdictArgsSchema: phase}}}

	offered := trimCoordinatorToolMetasForPlan(newOfferSelection(), toolsurface.Compile([]string{"submit_verdict", "read"}, nil), "", metas, nil, nil, phaseVerdictSchema(frame))
	var verdict tools.ToolMeta
	for _, meta := range offered {
		if meta.Name == "submit_verdict" {
			verdict = meta
		}
	}
	props, _ := verdict.ArgsSchema["properties"].(map[string]any)
	member, _ := props["verdict"].(map[string]any)
	if got := argdiag.Outline(member); got != "{verdict: CLAIMED}" {
		t.Fatalf("offered verdict member = %s, want the phase schema", got)
	}
	if _, ok := metas[0].ArgsSchema["additionalProperties"]; ok {
		t.Fatal("offering the phase schema mutated the catalog meta")
	}
	if outside := phaseVerdictSchema(inject.CoordinatorTurnFrame{}); outside != nil {
		t.Fatal("a turn outside a review phase got a phase verdict schema")
	}
}

func TestAskOffersProgressOnlyForAnActiveWorkflow(t *testing.T) {
	command := tools.ToolMeta{Name: "command", ArgsSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"line":            map[string]any{"type": "string"},
			"progress_update": map[string]any{"type": "object"},
		},
	}}
	loop := NewPromptLoop(PromptLoopDeps{Context: ContextDeps{
		Policy: registryTestPolicy{metas: []tools.ToolMeta{command, {Name: "update_progress"}}},
	}})
	sess := &api.Session{ID: "ask", AgentType: "coordinator", Mode: api.SessionModeAsk, WorkspacePath: "/project"}
	for _, tt := range []struct {
		name, runID string
		want        bool
	}{
		{"ordinary conversation", "", false},
		{"active workflow", "run-1", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{RunID: tt.runID}}
			offered, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, "coordinator", nil, 0, 8, frame, nil)
			testutil.FailErr(t, "compile Ask tool plan", err)
			if got := offered.Plan.Addressable("update_progress"); got != tt.want {
				t.Fatalf("update_progress addressable = %t, want %t", got, tt.want)
			}
			for _, meta := range offered.Metas {
				if meta.Name == "command" {
					properties := meta.ArgsSchema["properties"].(map[string]any)
					if _, got := properties["progress_update"]; got != tt.want {
						t.Fatalf("command progress_update offered = %t, want %t", got, tt.want)
					}
					return
				}
			}
			if tools.AllowedInAsk(command) {
				t.Fatal("read-only command was not offered")
			}
		})
	}
}

// offerSequence drives one session through tool joins and returns the tool
// names of every request, plus the ledger's standing record at the end.
type offerSequence struct {
	sess    *api.Session
	profile string
	metas   []tools.ToolMeta
	ledger  *turnload.Ledger
	jobs    bool
	last    *modelcall.PromptProvenance
}

func (o *offerSequence) loop() *PromptLoop {
	return NewPromptLoop(PromptLoopDeps{Context: ContextDeps{
		Policy:      registryTestPolicy{metas: o.metas},
		LoadedTools: o.ledger.Active,
		OfferOrder:  o.ledger.OfferOrder,
		LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
			return toolcontract.ResourcePresence{CommandJobs: o.jobs}
		},
	}})
}

func (o *offerSequence) request(t *testing.T) ([]string, []string) {
	t.Helper()
	turn, err := o.loop().Context.coordinatorToolsForTurn(context.Background(), o.sess, o.profile, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "project request tools", err)
	sent := modelcall.BuildPromptProvenance(nil, turn.Metas, o.sess.ID, o.profile, "turn")
	sent.ToolSelection = turn.selection
	if o.last != nil {
		previous := map[string]modelcall.PromptSourceEntry{}
		for _, src := range o.last.Sources {
			previous[src.SourceID] = src
		}
		changes := sent.ToolSelection.TransitionReceipts(o.last.ToolSelection, previous, sent.Sources)
		if len(changes) != len(sent.Sources)-len(previous) {
			t.Fatalf("tool joins do not match the recorded transitions: %v", changes)
		}
		for _, change := range changes {
			if _, prior := previous[change.SourceID]; prior || !slices.ContainsFunc(sent.Sources, change.Covers) ||
				(change.Reason != string(modelcall.ToolActivation) && change.Reason != string(modelcall.ToolResource)) {
				t.Fatalf("unexpected offer transition: %+v", change)
			}
		}
	}
	o.last = sent
	return namesOf(turn.Metas), turn.Plan.DeferredNames()
}

// assertJoinsAppend loads every loadable tool one at a time, in reverse name
// order so a name sort would insert each mid-list, with a live job appearing
// halfway. Each request's tools must extend the previous request's, and a
// restored session must offer the last request's order.
func assertJoinsAppend(t *testing.T, o *offerSequence) {
	t.Helper()
	prev, loadable := o.request(t)
	if len(loadable) < 2 {
		t.Fatalf("fixture offers too few loadable tools: %v", loadable)
	}
	slices.Sort(loadable)
	slices.Reverse(loadable)
	for i, name := range loadable {
		if i == len(loadable)/2 {
			o.jobs = true
		}
		o.ledger.Activate(o.sess.ID, []string{name}, "need "+name)
		next, _ := o.request(t)
		if len(next) < len(prev) || !slices.Equal(next[:len(prev)], prev) {
			t.Fatalf("loading %s rewrote the offered prefix:\nbefore %v\nafter  %v", name, prev, next)
		}
		if !slices.Contains(next, name) {
			t.Fatalf("loaded %s is not offered: %v", name, next)
		}
		prev = next
	}

	recorded := o.ledger.Standing(o.sess.ID)
	o.ledger = turnload.NewLedger()
	o.ledger.Restore(o.sess.ID, recorded, nil)
	o.ledger.BeginUndecidedTurn(o.sess.ID, turnload.TurnOpening{Loadable: loadable})
	restored, _ := o.request(t)
	if !slices.Equal(restored, prev) {
		t.Fatalf("restored session reordered its tools:\nbefore %v\nafter  %v", prev, restored)
	}
}

func TestJoinedToolsExtendTheOfferedPrefix(t *testing.T) {
	t.Run("coordinator", func(t *testing.T) {
		catalog, err := surfacecatalog.Load()
		testutil.FailErr(t, "load coordinator surfaces", err)
		seen := map[string]bool{}
		var metas []tools.ToolMeta
		for _, surfaceID := range catalog.SurfaceIDs() {
			row, _ := catalog.Surface(surfaceID)
			for _, name := range slices.Concat(row.FloorTools(), row.LoadableTools()) {
				if !seen[name] {
					seen[name] = true
					metas = append(metas, tools.ToolMeta{Name: name})
				}
			}
		}
		assertJoinsAppend(t, &offerSequence{
			sess:    &api.Session{ID: "coordinator", AgentType: prompts.CoordinatorProfileID, WorkspacePath: t.TempDir(), Posture: api.SessionPostureBuild},
			profile: prompts.CoordinatorProfileID,
			metas:   metas,
			ledger:  turnload.NewLedger(),
		})
	})
	t.Run("worker", func(t *testing.T) {
		metas := []tools.ToolMeta{{Name: "command"}, {Name: "edit"}}
		for _, name := range []string{"alpha_lookup", "command_output", "command_stop", "git_commit", "scan_query", "web_search"} {
			metas = append(metas, tools.ToolMeta{Name: name, Deferred: true})
		}
		assertJoinsAppend(t, &offerSequence{
			sess:    &api.Session{ID: "worker", ParentSessionID: "coordinator"},
			profile: "implementer",
			metas:   metas,
			ledger:  turnload.NewLedger(),
		})
	})
}
