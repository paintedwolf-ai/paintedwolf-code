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
	before := make(map[string]modelcall.PromptSourceEntry)
	for _, src := range previous.tools {
		before[src.SourceID] = src
	}
	var out []sentLayoutReceipt
	for _, r := range current.selection.TransitionReceipts(previous.selection, before, current.tools) {
		out = append(out, sentLayoutReceipt{Kind: string(r.Kind), Tier: string(r.Tier), Source: r.SourceID, Reason: r.Reason})
	}
	return out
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
	explained := map[string]bool{}
	for _, r := range current.Receipts {
		if r.Kind != string(modelcall.ReceiptToolSurfaceChange) {
			continue
		}
		if explained[r.Source] || before[r.Source] == after[r.Source] {
			return fmt.Errorf("receipt for unchanged tool %q", r.Source)
		}
		explained[r.Source] = true
	}
	for _, id := range slices.Concat(oldOrder, newOrder) {
		if !explained[id] && before[id] != after[id] {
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
