package turnload

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func sortedActive(l *Ledger, session string) []string {
	active := l.Active(session)
	out := make([]string, 0, len(active))
	for name := range active {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func TestFloorTransitionPreservesRequestedAndExpiresFloorOnly(t *testing.T) {
	t.Parallel()
	l := NewLedger()

	investigateFloor := []string{"ask_user", "command", "python", "recall", "request_tools", "update_progress"}
	investigateLoadable := []string{"answer_decision", "instruct_worker", "secret_generate", "task", "verify", "wait", "web_search", "worker_cancel", "worker_history"}
	allAuthorized := append(append([]string(nil), investigateFloor...), append(investigateLoadable, "promote_overlay", "preview_overlay", "reject_overlay", "shelve_overlay")...)

	// Receipt 5 equivalent: open investigate, predict secret_generate, request worker + web_search.
	l.BeginTurn("s1", TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        investigateFloor,
		Loadable:         investigateLoadable,
		Authorized:       allAuthorized,
		Boundary:         Boundary{Cache: CacheCold, Reason: ColdFirstTurn},
	}, predict("secret_generate"))
	l.Activate("s1", []string{"task", "instruct_worker", "worker_history", "wait", "worker_cancel", "answer_decision"}, "delegate and manage workers")
	l.Activate("s1", []string{"web_search"}, "look up API docs")

	wantStanding := "answer_decision,instruct_worker,secret_generate,task,wait,web_search,worker_cancel,worker_history"
	if got := standingNames(l, "s1"); got != wantStanding {
		t.Fatalf("investigate standing = %s, want %s", got, wantStanding)
	}
	if got := sortedActive(l, "s1"); !slices.Equal(got, []string{"answer_decision", "instruct_worker", "secret_generate", "task", "wait", "web_search", "worker_cancel", "worker_history"}) {
		t.Fatalf("investigate active = %v", got)
	}

	// Receipt 13 equivalent: move to implement_overlay_promote with worker + overlay tools on floor.
	promoteFloor := []string{"answer_decision", "ask_user", "command", "instruct_worker", "preview_overlay", "promote_overlay", "python", "recall", "reject_overlay", "request_tools", "shelve_overlay", "task", "update_progress", "verify", "wait", "worker_cancel", "worker_history"}
	promoteLoadable := []string{"secret_generate", "web_search"}
	promoteSurface := Surface{Immediate: promoteFloor, Loadable: promoteLoadable, Authorized: allAuthorized}

	if changed := l.ReconcileCatalog("s1", "u1", promoteSurface, ""); !changed {
		t.Fatal("visibility transition to promote floor must report changed")
	}
	if changed := l.ReconcileCatalog("s1", "u1", promoteSurface, ""); changed {
		t.Fatal("identical promote continuation must not report changed")
	}

	// Standing preserves every requested tool; Active includes only deferred-active tools.
	if got := standingNames(l, "s1"); got != wantStanding {
		t.Fatalf("promote standing lost requested tools: %s", got)
	}
	if got := sortedActive(l, "s1"); !slices.Equal(got, []string{"secret_generate", "web_search"}) {
		t.Fatalf("promote active = %v, want only deferred tools [secret_generate web_search]", got)
	}

	// Restart from the visibility receipt captured on the promote floor.
	// Before fresh reconciliation, restoration must NOT confer active authority.
	visibilityStanding := l.Standing("s1")
	restarted := NewLedger()
	restarted.Restore("s1", visibilityStanding, nil)
	if active := restarted.Active("s1"); len(active) != 0 {
		t.Fatalf("restored session conferred active tools before reconciliation: %v", active)
	}
	if got := standingNames(restarted, "s1"); got != wantStanding {
		t.Fatalf("restored standing before reconciliation = %s, want %s", got, wantStanding)
	}

	// Receipt 14 equivalent: return to implement_investigate (warm continuation).
	investigateSurface := Surface{Immediate: investigateFloor, Loadable: investigateLoadable, Authorized: allAuthorized}
	if changed := restarted.ReconcileCatalog("s1", "u1", investigateSurface, ""); !changed {
		t.Fatal("return to investigate must report changed")
	}
	if got := standingNames(restarted, "s1"); got != wantStanding {
		t.Fatalf("return standing = %s, want %s", got, wantStanding)
	}
	wantRestoredActive := []string{"answer_decision", "instruct_worker", "secret_generate", "task", "wait", "web_search", "worker_cancel", "worker_history"}
	if got := sortedActive(restarted, "s1"); !slices.Equal(got, wantRestoredActive) {
		t.Fatalf("return active = %v, want %v", got, wantRestoredActive)
	}
	// Floor-only tools from promote (promote_overlay, verify) must NOT leak into standing or active.
	for _, floorOnly := range []string{"promote_overlay", "preview_overlay", "reject_overlay", "shelve_overlay", "verify"} {
		if restarted.Active("s1")[floorOnly] {
			t.Fatalf("floor-only tool %s leaked into active after leaving promote", floorOnly)
		}
		for _, load := range restarted.Standing("s1").Tools {
			if load.Tool == floorOnly {
				t.Fatalf("floor-only tool %s leaked into standing after leaving promote", floorOnly)
			}
		}
	}
}

func TestClosedParkAndRestrictedSurfacesPreserveRequestedWithoutMakingAbsentCallable(t *testing.T) {
	t.Parallel()
	l := NewLedger()
	investigateFloor := []string{"ask_user", "command", "recall", "request_tools"}
	investigateLoadable := []string{"instruct_worker", "web_search", "worker_history"}
	authorized := []string{"ask_user", "command", "instruct_worker", "recall", "request_tools", "web_search", "worker_history"}

	l.BeginTurn("s1", TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        investigateFloor,
		Loadable:         investigateLoadable,
		Authorized:       authorized,
		Boundary:         Boundary{Cache: CacheCold, Reason: ColdFirstTurn},
	}, Decision{})
	l.Activate("s1", []string{"instruct_worker", "worker_history"}, "follow up")
	l.Activate("s1", []string{"web_search"}, "check docs")

	// Closed park surface: no discovery, empty loadable, instruct_worker immediate, web_search temporarily absent.
	parkFloor := []string{"ask_user", "command", "instruct_worker", "recall", "worker_history"}
	l.ReconcileCatalog("s1", "u1", Surface{Immediate: parkFloor, Loadable: nil, Authorized: authorized}, "")
	if got := standingNames(l, "s1"); got != "instruct_worker,web_search,worker_history" {
		t.Fatalf("park standing = %s", got)
	}
	if active := l.Active("s1"); len(active) != 0 {
		t.Fatalf("park must have no active deferred tools (absent web_search must not be active): %v", active)
	}

	// Restricted phase (plan_stub): both tools are absent from surface yet remain authorized.
	stubFloor := []string{"ask_user", "command", "recall"}
	l.ReconcileCatalog("s1", "u1", Surface{Immediate: stubFloor, Loadable: nil, Authorized: authorized}, "")
	if got := standingNames(l, "s1"); got != "instruct_worker,web_search,worker_history" {
		t.Fatalf("restricted phase standing = %s", got)
	}
	if active := l.Active("s1"); len(active) != 0 {
		t.Fatalf("restricted phase must have no active tools: %v", active)
	}

	// Return to investigate: all requested tools return to active.
	l.ReconcileCatalog("s1", "u1", Surface{Immediate: investigateFloor, Loadable: investigateLoadable, Authorized: authorized}, "")
	if got := sortedActive(l, "s1"); !slices.Equal(got, []string{"instruct_worker", "web_search", "worker_history"}) {
		t.Fatalf("restored investigate active = %v", got)
	}
}

func TestProviderSwitchColdEvictsPredictedAndPreservesRequested(t *testing.T) {
	t.Parallel()
	l := NewLedger()
	floor := []string{"command", "request_tools"}
	loadable := []string{"instruct_worker", "secret_generate", "web_search"}
	authorized := append(append([]string(nil), floor...), loadable...)

	l.BeginTurn("s1", TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        floor,
		Loadable:         loadable,
		Authorized:       authorized,
		Boundary:         Boundary{Cache: CacheCold, Reason: ColdFirstTurn},
	}, predict("secret_generate"))
	l.Activate("s1", []string{"instruct_worker", "web_search"}, "run follow-ups")

	// Cross a closed park floor, then open a cold turn due to provider switch.
	l.ReconcileCatalog("s1", "u1", Surface{Immediate: []string{"command", "instruct_worker"}, Authorized: authorized}, "")
	l.BeginTurn("s1", TurnOpening{
		OpeningMessageID: "u2",
		Immediate:        floor,
		Loadable:         loadable,
		Authorized:       authorized,
		Boundary:         Boundary{Cache: CacheCold, Reason: ColdModelChanged},
	}, Decision{})

	if got := standingNames(l, "s1"); got != "instruct_worker,web_search" {
		t.Fatalf("after cold provider switch standing = %s, want instruct_worker,web_search", got)
	}
	if got := sortedActive(l, "s1"); !slices.Equal(got, []string{"instruct_worker", "web_search"}) {
		t.Fatalf("after cold provider switch active = %v", got)
	}

	// BeginUndecidedTurn on cold boundary also preserves requested and evicts predicted.
	l.BeginTurn("s1", TurnOpening{
		OpeningMessageID: "u3",
		Immediate:        floor,
		Loadable:         loadable,
		Authorized:       authorized,
		Boundary:         warm,
	}, predict("secret_generate"))
	l.BeginUndecidedTurn("s1", TurnOpening{
		OpeningMessageID: "u4",
		Immediate:        floor,
		Loadable:         loadable,
		Authorized:       authorized,
		Boundary:         cold,
	})
	if got := standingNames(l, "s1"); got != "instruct_worker,web_search" {
		t.Fatalf("after cold undecided turn standing = %s", got)
	}
}

func TestRevokedPermissionAndMCPIdentityCollisionPruneStanding(t *testing.T) {
	t.Parallel()
	l := NewLedger()
	floor := []string{"command", "request_tools"}
	loadable := []string{"instruct_worker", "mcp_lookup", "web_search"}
	authorized := append(append([]string(nil), floor...), loadable...)
	idsA := map[string]string{"mcp_lookup": "mcp:server-a"}

	l.BeginTurn("s1", TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        floor,
		Loadable:         loadable,
		Authorized:       authorized,
		Identities:       idsA,
		Boundary:         Boundary{Cache: CacheCold, Reason: ColdFirstTurn},
	}, Decision{})
	l.Activate("s1", []string{"instruct_worker", "mcp_lookup", "web_search"}, "need tools")

	// Revoke web_search (removed from Authorized) and collide mcp_lookup onto server-b.
	idsB := map[string]string{"mcp_lookup": "mcp:server-b"}
	revokedAuth := []string{"command", "instruct_worker", "mcp_lookup", "request_tools"}
	l.ReconcileCatalog("s1", "u1", Surface{
		Immediate:  floor,
		Loadable:   []string{"instruct_worker", "mcp_lookup"},
		Authorized: revokedAuth,
		Identities: idsB,
	}, "")

	if got := standingNames(l, "s1"); got != "instruct_worker" {
		t.Fatalf("after revocation and MCP collision standing = %s, want instruct_worker", got)
	}
	if got := sortedActive(l, "s1"); !slices.Equal(got, []string{"instruct_worker"}) {
		t.Fatalf("after revocation and MCP collision active = %v", got)
	}
	if got := l.Needed("s1"); !slices.Equal(got, []string{"instruct_worker"}) {
		t.Fatalf("revoked and replaced tools kept their requests: %v", got)
	}

	// Even if web_search becomes authorized again later, it was pruned and must not resurrect.
	l.ReconcileCatalog("s1", "u1", Surface{Immediate: floor, Loadable: loadable, Authorized: authorized, Identities: idsB}, "")
	if got := standingNames(l, "s1"); got != "instruct_worker" {
		t.Fatalf("pruned tools must not resurrect: %s", got)
	}

	// Legacy receipt without MCP identity must not inherit an MCP tool on restore.
	restored := NewLedger()
	restored.Restore("s2", Standing{Tools: []Load{{Tool: "mcp_lookup", Source: SourceRequested, Need: "legacy"}}}, nil)
	restored.ReconcileCatalog("s2", "opening", Surface{Immediate: floor, Loadable: []string{"mcp_lookup"}, Authorized: revokedAuth, Identities: idsB}, "")
	if got := standingNames(restored, "s2"); got != "" {
		t.Fatalf("legacy MCP load without matching identity survived: %s", got)
	}
}

func TestLegacyEmptyReceiptRestoresWithoutInventingRequests(t *testing.T) {
	t.Parallel()
	history := []api.Message{
		{ID: "a1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "request_tools"}}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			ToolCallID: "c1", AssistantMessageID: "a1", Tool: "request_tools", Outcome: api.ToolResultOutcomeCompleted,
			Content:    `{"need":"manage workers","loaded":["instruct_worker"]}`,
			Invocation: &api.InvocationReceipt{Tool: "request_tools", Owner: "tool_surface", Status: api.InvocationStatusCompleted, Invoked: api.InvocationInvokedPtr(true)},
		}},
	}
	var empty Standing
	testutil.FailErr(t, "unmarshal empty standing", json.Unmarshal([]byte(`{}`), &empty))

	l := NewLedger()
	l.Restore("s1", empty, history)
	if len(l.Standing("s1").Tools) != 0 || l.Active("s1") != nil {
		t.Fatalf("legacy empty receipt invented standing requests: standing=%+v active=%v", l.Standing("s1"), l.Active("s1"))
	}
	if !reflect.DeepEqual(l.Needed("s1"), []string{"instruct_worker"}) {
		t.Fatalf("needed = %v, want [instruct_worker]", l.Needed("s1"))
	}
}
