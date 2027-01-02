package promptcache

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// transitionReceipts asks the production selection which tool changes the
// decisions of two adjacent sends authorize.
func transitionReceipts(previous, current sentLayout) []sentLayoutReceipt {
	before := sentSources(previous)
	var out []sentLayoutReceipt
	for _, r := range current.selection.TransitionReceipts(previous.selection, before, current.tools) {
		receipt := sentLayoutReceipt{
			Kind: string(r.Kind), Tier: string(r.Tier), Source: r.SourceID, Reason: r.Reason, Revision: r.Revision,
			Previous: previous.call, Current: current.call,
		}
		if src, ok := before[r.SourceID]; ok {
			receipt.Before = hex.EncodeToString(src.ContentDigest[:])
		}
		for _, src := range current.tools {
			if src.SourceID == r.SourceID {
				receipt.After = hex.EncodeToString(src.ContentDigest[:])
			}
		}
		out = append(out, receipt)
	}
	for _, r := range current.standing.TransitionReceipts(previous.standing, before, current.standingEntries) {
		receipt := sentLayoutReceipt{
			Kind: string(r.Kind), Tier: string(r.Tier), Source: r.SourceID, Reason: r.Reason,
			Revision: r.Revision, RequestID: r.RequestID,
			Previous: previous.call, Current: current.call,
		}
		if src, ok := before[r.SourceID]; ok {
			receipt.Before = hex.EncodeToString(src.ContentDigest[:])
		}
		for _, src := range current.standingEntries {
			if src.SourceID == r.SourceID {
				receipt.After = hex.EncodeToString(src.ContentDigest[:])
			}
		}
		out = append(out, receipt)
	}
	if current.history.Present {
		for _, r := range current.history.TransitionReceipts(previous.history, previous.history.Present) {
			out = append(out, sentLayoutReceipt{
				Kind: string(r.Kind), Tier: string(r.Tier), Source: r.SourceID, Reason: r.Reason,
				Revision: r.Revision, RequestID: r.RequestID, From: r.OrdFrom, Through: r.OrdThrough,
				Previous: previous.call, Current: current.call,
			})
		}
	}
	return out
}

// sentSources are the tools and standing messages one send carried.
func sentSources(layout sentLayout) map[string]modelcall.PromptSourceEntry {
	out := make(map[string]modelcall.PromptSourceEntry, len(layout.tools)+len(layout.standingEntries))
	for _, src := range slices.Concat(layout.tools, layout.standingEntries) {
		out[src.SourceID] = src
	}
	return out
}

// takingPart is a request in whose procedures exactly these tools take part.
func takingPart(participating ...string) func([]string) []string {
	return func(tools []string) []string {
		return slices.DeleteFunc(slices.Clone(tools), func(tool string) bool { return !slices.Contains(participating, tool) })
	}
}

func toolInventory(layout sentLayout) (map[string]string, []string, error) {
	inventory := make(map[string]string)
	var order []string
	for _, src := range layout.Sources {
		if src.Tier != string(modelcall.PromptSourceTierTools) {
			continue
		}
		if _, dup := inventory[src.ID]; dup || src.ID == "" || src.Digest == "" {
			return nil, nil, fmt.Errorf("invalid tool source %q", src.ID)
		}
		if len(order) >= len(layout.tools) {
			return nil, nil, fmt.Errorf("unoffered tool %q in host layout", src.ID)
		}
		actual := layout.tools[len(order)]
		if actual.SourceID != src.ID || layout.selection[src.ID].Offered != actual.ContentDigest || hex.EncodeToString(actual.ContentDigest[:]) != src.Digest {
			return nil, nil, fmt.Errorf("tool %q differs from dispatch", src.ID)
		}
		order = append(order, src.ID)
		inventory[src.ID] = src.Digest
	}
	if len(order) != len(layout.tools) {
		return nil, nil, fmt.Errorf("dispatch has %d tools but layout has %d", len(layout.tools), len(order))
	}
	return inventory, order, nil
}

// validateToolTransitions requires every dispatched tool change between two
// sends to carry exactly one production receipt, no receipt for an unchanged
// tool, and surviving tools in their previous order.
func validateToolTransitions(previous, current sentLayout) error {
	before, oldOrder, err := toolInventory(previous)
	if err != nil {
		return err
	}
	after, newOrder, err := toolInventory(current)
	if err != nil {
		return err
	}
	receipts := map[string]sentLayoutReceipt{}
	for _, r := range current.Receipts {
		if r.Kind != string(modelcall.ReceiptToolSurfaceChange) {
			continue
		}
		if _, dup := receipts[r.Source]; dup || r.Tier != string(modelcall.PromptSourceTierTools) ||
			r.Previous != previous.call || r.Current != current.call || r.Reason == "" ||
			r.Before != before[r.Source] || r.After != after[r.Source] || r.Before == r.After {
			return fmt.Errorf("invalid transition for %q", r.Source)
		}
		old, next := previous.selection[r.Source], current.selection[r.Source]
		if r.Before == "" || r.After == "" {
			if r.Reason != string(next.Authority) || old.Authority == "" || old.Authority == next.Authority {
				return fmt.Errorf("no admission change for %q", r.Source)
			}
		} else if !modelcall.IsAdmittedSchemaAuthority(next.Schema) || r.Reason != string(next.Schema) || old.Schema != next.Schema || old.Binding != next.Binding || old.Input != next.Input || old.Option == next.Option {
			return fmt.Errorf("no projection change for %q", r.Source)
		}
		receipts[r.Source] = r
	}
	for _, id := range slices.Concat(oldOrder, newOrder) {
		if _, ok := receipts[id]; !ok && before[id] != after[id] {
			return fmt.Errorf("unexplained tool change %q", id)
		}
	}
	oldOrder = slices.DeleteFunc(oldOrder, func(id string) bool { return after[id] == "" })
	newOrder = slices.DeleteFunc(newOrder, func(id string) bool { return before[id] == "" })
	if !slices.Equal(oldOrder, newOrder) {
		return fmt.Errorf("surviving tools reordered from %v to %v", oldOrder, newOrder)
	}
	return nil
}

func standingInventory(layout sentLayout) (map[string]string, []string, string, error) {
	inventory := make(map[string]string)
	var order []string
	var revision string
	for _, src := range layout.Sources {
		if src.Tier != string(modelcall.PromptSourceTierStanding) {
			continue
		}
		if _, dup := inventory[src.ID]; dup || src.ID == "" || src.Digest == "" {
			return nil, nil, "", fmt.Errorf("invalid standing source %q", src.ID)
		}
		if len(layout.standingEntries) > 0 {
			if len(order) >= len(layout.standingEntries) {
				return nil, nil, "", fmt.Errorf("unrecorded standing source %q in host layout", src.ID)
			}
			actual := layout.standingEntries[len(order)]
			if actual.SourceID != src.ID || hex.EncodeToString(actual.ContentDigest[:]) != src.Digest {
				return nil, nil, "", fmt.Errorf("standing source %q differs from dispatch", src.ID)
			}
			if revision == "" {
				revision = actual.Revision
			}
		}
		order = append(order, src.ID)
		inventory[src.ID] = src.Digest
	}
	if len(layout.standingEntries) > 0 && len(order) != len(layout.standingEntries) {
		return nil, nil, "", fmt.Errorf("dispatch has %d standing sources but layout has %d", len(layout.standingEntries), len(order))
	}
	return inventory, order, revision, nil
}

func validateStandingTransitions(previous, current sentLayout) error {
	before, oldOrder, _, err := standingInventory(previous)
	if err != nil {
		return err
	}
	after, newOrder, revision, err := standingInventory(current)
	if err != nil {
		return err
	}
	eligibleActs := make(map[string]bool)
	if before[modelcall.StandingToolProceduresSourceID] != after[modelcall.StandingToolProceduresSourceID] {
		for _, act := range current.standing.EligibleActivationsSince(previous.standing, sentSources(previous)) {
			eligibleActs[act.RequestID()] = true
		}
	}
	surfaceTransitioned := previous.standing.SurfaceID != "" && current.standing.SurfaceID != "" && previous.standing.SurfaceID != current.standing.SurfaceID

	covered := make(map[string]bool)
	seenReqIDs := make(map[string]bool)
	seenSurfaceSources := make(map[string]bool)
	for _, r := range current.Receipts {
		if r.Kind != string(modelcall.ReceiptStandingDecision) {
			continue
		}
		if r.Tier != string(modelcall.PromptSourceTierStanding) || r.Source == "" ||
			r.Previous != previous.call || r.Current != current.call ||
			r.Before != before[r.Source] || r.After != after[r.Source] || r.Before == r.After {
			return fmt.Errorf("invalid standing transition for %q", r.Source)
		}
		if revision != "" && r.Revision != revision {
			return fmt.Errorf("stale standing transition revision %q for %q (want %q)", r.Revision, r.Source, revision)
		}
		switch modelcall.StandingDecisionAuthority(r.Reason) {
		case modelcall.StandingAuthorityRequestTools, modelcall.StandingAuthorityTurnLoad:
			if r.Source != modelcall.StandingToolProceduresSourceID {
				return fmt.Errorf("%s standing receipt cannot authorize %q", r.Reason, r.Source)
			}
			if r.RequestID == "" || !eligibleActs[r.RequestID] || seenReqIDs[r.RequestID] {
				return fmt.Errorf("invalid, unrelated, or duplicate standing receipt %q", r.RequestID)
			}
			seenReqIDs[r.RequestID] = true
		case modelcall.StandingAuthorityWorkflowSurface:
			if !surfaceTransitioned {
				return fmt.Errorf("workflow surface standing receipt for %q without surface transition", r.Source)
			}
			if r.Source != modelcall.StandingSystemPromptSourceID && r.Source != modelcall.StandingToolProceduresSourceID {
				return fmt.Errorf("workflow surface standing receipt cannot authorize %q", r.Source)
			}
			if seenSurfaceSources[r.Source] {
				return fmt.Errorf("duplicate workflow surface standing receipt for %q", r.Source)
			}
			seenSurfaceSources[r.Source] = true
		default:
			return fmt.Errorf("unknown standing transition authority %q for %q", r.Reason, r.Source)
		}
		covered[r.Source] = true
	}
	// Require every eligible load to carry its own receipt even when a
	// concurrent workflow surface transition receipt is present.
	for reqID := range eligibleActs {
		if !seenReqIDs[reqID] {
			return fmt.Errorf("missing standing receipt %q masked by concurrent transition", reqID)
		}
	}
	for _, id := range slices.Concat(oldOrder, newOrder) {
		if !covered[id] && before[id] != after[id] {
			return fmt.Errorf("unexplained standing change %q", id)
		}
	}
	oldOrder = slices.DeleteFunc(oldOrder, func(id string) bool { return after[id] == "" })
	newOrder = slices.DeleteFunc(newOrder, func(id string) bool { return before[id] == "" })
	if !slices.Equal(oldOrder, newOrder) {
		return fmt.Errorf("surviving standing sources reordered from %v to %v", oldOrder, newOrder)
	}
	return nil
}

// TestDispatchSelectionOwnership dispatches real requests and reads the tool
// changes the host's prompt-cache ledger attributes: loading or withdrawing a
// tool is one authorized change under the deciding authority, and a repeated
// selection changes nothing.
func TestDispatchSelectionOwnership(t *testing.T) {
	ctx := context.Background()
	env := newRestartDispatchEnv(t, time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), t.Name())
	schema := recallToolMeta(t).ArgsSchema
	send := func(rev string, active bool) observability.PromptCacheObservation {
		t.Helper()
		all := []tools.ToolMeta{{Name: "first", ArgsSchema: schema}, {Name: "second", ArgsSchema: schema}, {Name: "joined", ArgsSchema: schema}}
		s := make(modelcall.ToolSelection)
		s.Withhold(all[2].Name, modelcall.ToolDeferred)
		if !active {
			all = all[:2]
		}
		for _, tool := range all {
			s.Decide(tool, tool, modelcall.ToolActivation, "", nil)
		}
		messages := []api.Message{
			{ID: "system", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "opening", Ord: 1, Role: api.MessageRoleUser, Content: "request", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		}
		req := modelcall.CompletionRequest{
			Model: env.ns.Model, Tools: all, Messages: messages,
			Debug: modelcall.RequestDebug{SessionID: t.Name(), AgentType: "coord", Purpose: "turn", ProducerKind: modelcall.ProducerCoordinator},
		}
		req.Provenance = modelcall.BuildPromptProvenance(messages, all, t.Name(), "coord", rev)
		req.Provenance.ToolSelection = s
		env.clk.Advance(10 * time.Second)
		obs := env.dispatchRequest(ctx, req).obs
		testutil.FailErr(t, "validate break ledger at "+rev, providerwire.ValidateBreakLedger(obs))
		return obs
	}
	send("start", false)
	for _, step := range []struct {
		rev    string
		active bool
		reason modelcall.ToolAuthority
	}{
		{"load", true, modelcall.ToolActivation},
		{"repeat", true, ""},
		{"withdraw", false, modelcall.ToolDeferred},
		{"reload", true, modelcall.ToolActivation},
	} {
		obs := send(step.rev, step.active)
		var changes []observability.PromptCacheSemanticChange
		for _, ch := range obs.SemanticChanges {
			if ch.Tier == string(modelcall.PromptSourceTierTools) {
				changes = append(changes, ch)
			}
		}
		if obs.UnattributedEdits != 0 {
			t.Fatalf("%s: %d unattributed edits in %+v", step.rev, obs.UnattributedEdits, obs.SemanticChanges)
		}
		if step.reason == "" {
			if len(changes) != 0 {
				t.Fatalf("%s: unchanged selection recorded tool changes %+v", step.rev, changes)
			}
			continue
		}
		if len(changes) != 1 || changes[0].SourceID != "tool:joined" || changes[0].Cause != observability.BreakCauseAuthorizedChange ||
			changes[0].ReceiptKind != string(modelcall.ReceiptToolSurfaceChange) || changes[0].ReceiptReason != string(step.reason) {
			t.Fatalf("%s: want one %s change of tool:joined, got %+v", step.rev, step.reason, changes)
		}
	}
}

func TestValidateStandingTransitionsDispatchBoundContract(t *testing.T) {
	l := newHostSendLedger(t, t.Name())
	send := func(call, rev, sys, proc, extra string, state modelcall.StandingState) sentLayout {
		t.Helper()
		msgs := []api.Message{{Role: api.MessageRoleSystem, Content: sys, PromptCacheBreakpoint: api.PromptCacheTierStanding}}
		if proc != "" {
			msgs[0].PromptCacheBreakpoint = api.PromptCacheTierNone
			msgs = append(msgs, api.Message{
				ID:                    modelcall.StandingToolProceduresMessageID,
				Role:                  api.MessageRoleSystem,
				Content:               proc,
				PromptCacheBreakpoint: api.PromptCacheTierStanding,
			})
		}
		if extra != "" {
			msgs = append(msgs, api.Message{
				ID:                    "unrelated",
				Role:                  api.MessageRoleSystem,
				Content:               extra,
				PromptCacheBreakpoint: api.PromptCacheTierStanding,
			})
		}
		msgs = append(msgs, api.Message{ID: "opening", Role: api.MessageRoleUser, Content: "request", Ord: 1, PromptCacheBreakpoint: api.PromptCacheTierHistory})
		prov := modelcall.BuildPromptProvenance(msgs, nil, "session", "coordinator", rev)
		prov.Standing = state
		recordSentLayout(l.route, call, modelcall.CompletionRequest{Messages: msgs, Provenance: prov})
		value, _ := l.layouts.Load(call)
		return value.(sentLayout)
	}

	s0 := send("send-0", "gen:0", "sys-v1", "", "", modelcall.StandingState{SurfaceID: "implement_investigate"})

	// Two distinct participating activations in one transition produce two distinct request_tools receipts and pass.
	s1 := send("send-1", "gen:0", "sys-v1", "proc-fetch-verify", "", modelcall.StandingState{
		SurfaceID: "implement_investigate",
		Activations: []modelcall.StandingActivation{
			{ID: 1, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"fetch_url"}},
			{ID: 2, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"verify"}},
		},
		ProcedureTools: takingPart("fetch_url", "verify"),
	})
	s1.Receipts = transitionReceipts(s0, s1)
	if err := validateAppendOnly(s0, s1); err != nil {
		t.Fatalf("two distinct participating request_tools activations failed: %v", err)
	}
	seenIDs := map[string]bool{}
	for _, r := range s1.Receipts {
		if r.Kind == string(modelcall.ReceiptStandingDecision) && r.Reason == string(modelcall.StandingAuthorityRequestTools) {
			seenIDs[r.RequestID] = true
		}
	}
	if !seenIDs["request_tools:1"] || !seenIDs["request_tools:2"] || len(seenIDs) != 2 {
		t.Fatalf("distinct request IDs = %v, want request_tools:1 and request_tools:2", seenIDs)
	}

	// An activation unrelated to participating procedure inputs must not authorize a procedure edit.
	unrelatedAct := send("send-unrelated-act", "gen:0", "sys-v1", "proc-unrelated-edit", "", modelcall.StandingState{
		SurfaceID:      "implement_investigate",
		Activations:    []modelcall.StandingActivation{{ID: 9, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"no_procedure_tool"}}},
		ProcedureTools: takingPart(),
	})
	unrelatedAct.Receipts = transitionReceipts(s0, unrelatedAct)
	if err := validateAppendOnly(s0, unrelatedAct); err == nil {
		t.Fatal("expected unrelated activation without participating procedure input to fail")
	}

	// Duplicate request_tools receipt for the same activating request must fail.
	dupReq := s1
	dupReq.Receipts = append(slices.Clone(s1.Receipts), s1.Receipts[0])
	if err := validateAppendOnly(s0, dupReq); err == nil {
		t.Fatal("expected duplicate request_tools receipt to fail")
	}

	// Stale revision on standing receipt must fail.
	staleRev := s1
	staleRev.Receipts = slices.Clone(s1.Receipts)
	staleRev.Receipts[0].Revision = "gen:stale"
	if err := validateAppendOnly(s0, staleRev); err == nil {
		t.Fatal("expected stale standing receipt revision to fail")
	}

	// Replaying an earlier call's receipt must fail.
	staleCall := s1
	staleCall.Receipts = slices.Clone(s1.Receipts)
	staleCall.Receipts[0].Previous = "send-1"
	if err := validateAppendOnly(s0, staleCall); err == nil {
		t.Fatal("expected cross-call replayed standing receipt to fail")
	}

	// A request_tools receipt cannot excuse a standing:system_prompt change.
	wrongSource := send("send-wrong", "gen:0", "sys-tampered", "proc-fetch-verify", "", s1.standing)
	wrongSource.Receipts = append(transitionReceipts(s0, wrongSource), sentLayoutReceipt{
		Kind:      string(modelcall.ReceiptStandingDecision),
		Tier:      string(modelcall.PromptSourceTierStanding),
		Source:    modelcall.StandingSystemPromptSourceID,
		Reason:    string(modelcall.StandingAuthorityRequestTools),
		Revision:  "gen:0",
		RequestID: "request_tools:1",
		Previous:  s0.call,
		Current:   wrongSource.call,
		Before:    s0.Sources[0].Digest,
		After:     wrongSource.Sources[0].Digest,
	})
	if err := validateAppendOnly(s0, wrongSource); err == nil {
		t.Fatal("expected request_tools receipt targeting standing:system_prompt to fail")
	}

	// Coincident workflow surface switch AND participating activation preserves both authorities and passes.
	s2 := send("send-2", "gen:0", "sys-park", "proc-park-web", "", modelcall.StandingState{
		SurfaceID: "implement_park",
		Activations: []modelcall.StandingActivation{
			{ID: 1, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"fetch_url"}},
			{ID: 2, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"verify"}},
			{ID: 3, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"web_search"}},
		},
		ProcedureTools: takingPart("fetch_url", "verify", "web_search"),
	})
	s2.Receipts = transitionReceipts(s1, s2)
	if err := validateAppendOnly(s1, s2); err != nil {
		t.Fatalf("coincident surface switch + participating activation failed: %v", err)
	}
	// Dropping the request_tools receipt while keeping the concurrent workflow_surface_transition receipt must fail.
	maskedMissingReq := s2
	maskedMissingReq.Receipts = slices.DeleteFunc(slices.Clone(s2.Receipts), func(r sentLayoutReceipt) bool {
		return r.Reason == string(modelcall.StandingAuthorityRequestTools)
	})
	if err := validateAppendOnly(s1, maskedMissingReq); err == nil {
		t.Fatal("expected missing request_tools receipt masked by concurrent surface receipt to fail")
	}

	// An unrelated standing source changing on a workflow surface switch must still fail.
	unrelated := send("send-3", "gen:0", "sys-synth", "proc-synth", "rogue-standing", modelcall.StandingState{
		SurfaceID:      "implement_synthesis",
		Activations:    s2.standing.Activations,
		ProcedureTools: takingPart("fetch_url", "verify", "web_search"),
	})
	unrelated.Receipts = transitionReceipts(s2, unrelated)
	if err := validateAppendOnly(s2, unrelated); err == nil {
		t.Fatal("expected unrelated standing source during surface switch to fail")
	}
}

func TestValidateToolTransitionsAdmitsCommandEffectsAuthority(t *testing.T) {
	l := newHostSendLedger(t, t.Name())
	unprojected := tools.ToolMeta{Name: "command", Description: "base command", ArgsSchema: map[string]any{"type": "object"}}
	send := func(call, desc string, effects []string) sentLayout {
		t.Helper()
		offered := tools.ToolMeta{Name: "command", Description: desc, ArgsSchema: map[string]any{"type": "object"}}
		s := make(modelcall.ToolSelection)
		s.Decide(unprojected, offered, modelcall.ToolSurface, modelcall.ToolCommandEffects, effects)
		messages := []api.Message{
			{ID: "system", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		}
		prov := modelcall.BuildPromptProvenance(messages, []tools.ToolMeta{offered}, "session", "coordinator", "same")
		prov.ToolSelection = s
		recordSentLayout(l.route, call, modelcall.CompletionRequest{Tools: []tools.ToolMeta{offered}, Messages: messages, Provenance: prov})
		value, _ := l.layouts.Load(call)
		return value.(sentLayout)
	}
	investigate := send("send-1", "base command mutation external", []string{"read_only", "mutation", "external_exec", "network_egress"})
	park := send("send-2", "base command", []string{"read_only"})
	park.Receipts = transitionReceipts(investigate, park)
	if !slices.ContainsFunc(park.Receipts, func(r sentLayoutReceipt) bool {
		return r.Source == "tool:command" && r.Reason == string(modelcall.ToolCommandEffects)
	}) {
		t.Fatalf("transition receipts = %+v, want %s receipt for tool:command", park.Receipts, modelcall.ToolCommandEffects)
	}
	if err := validateToolTransitions(investigate, park); err != nil {
		t.Fatalf("valid command_effects transition failed: %v", err)
	}
	// If the option did not change, no transition receipt is emitted and validation rejects the edit.
	unexplained := send("send-3", "base command drifted", []string{"read_only"})
	unexplained.Receipts = transitionReceipts(park, unexplained)
	if err := validateToolTransitions(park, unexplained); err == nil {
		t.Fatal("expected unexplained command description change with identical option to fail")
	}
}
