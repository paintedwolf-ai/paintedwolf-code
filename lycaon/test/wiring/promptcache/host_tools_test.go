package promptcache

import (
	"encoding/hex"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func transitionReceipts(previous, current sentLayout) []sentLayoutReceipt {
	before := make(map[string]modelcall.PromptSourceEntry)
	for _, src := range previous.tools {
		before[src.SourceID] = src
	}
	var out []sentLayoutReceipt
	for _, r := range current.selection.TransitionReceipts(previous.selection, before, current.tools) {
		receipt := sentLayoutReceipt{
			Kind: string(r.Kind), Tier: string(r.Tier), Source: r.SourceID, Reason: r.Reason,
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

// P4 validates the recorded layout independently of the plan used to explain it.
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
		} else if r.Reason != string(next.Schema) || old.Schema != next.Schema || old.Binding != next.Binding || old.Input != next.Input || old.Option == next.Option {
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

func TestDispatchSelectionOwnership(t *testing.T) {
	l := newHostSendLedger(t, t.Name())
	send := func(call string, active bool) sentLayout {
		t.Helper()
		all := []tools.ToolMeta{{Name: "first"}, {Name: "second"}, {Name: "joined"}}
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
			{ID: "opening", Role: api.MessageRoleUser, Content: "request", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		}
		prov := modelcall.BuildPromptProvenance(messages, all, "session", "agent", "same")
		prov.ToolSelection = s
		recordSentLayout(l.route, call, modelcall.CompletionRequest{Tools: all, Messages: messages, Provenance: prov})
		value, ok := l.layouts.Load(call)
		if !ok {
			t.Fatal("no layout for dispatched request")
		}
		return value.(sentLayout)
	}
	prev := send("start", false)
	for _, step := range []struct {
		call   string
		active bool
	}{{"load", true}, {"repeat", true}, {"withdraw", false}, {"reload", true}} {
		next := send(step.call, step.active)
		next.Receipts = transitionReceipts(prev, next)
		if err := validateAppendOnly(prev, next); err != nil {
			t.Fatalf("valid %s: %v", step.call, err)
		}
		mutate := func(name string, change func(*sentLayout)) {
			t.Helper()
			copy := next
			copy.Sources = slices.Clone(next.Sources)
			copy.Receipts = slices.Clone(next.Receipts)
			copy.tools = slices.Clone(next.tools)
			change(&copy)
			if validateAppendOnly(prev, copy) == nil {
				t.Fatalf("%s accepted %s", step.call, name)
			}
		}
		mutate("dispatch drift", func(s *sentLayout) { s.tools[0].ContentDigest[0]++ })
		mutate("survivor reorder", func(s *sentLayout) {
			s.Sources[0], s.Sources[1] = s.Sources[1], s.Sources[0]
			s.tools[0], s.tools[1] = s.tools[1], s.tools[0]
		})
		for i := range next.Sources {
			mutate("unrelated edit in "+next.Sources[i].Tier, func(s *sentLayout) { s.Sources[i].Digest += "0" })
		}
		if len(next.Receipts) > 0 {
			mutate("missing", func(s *sentLayout) { s.Receipts = nil })
			mutate("replay", func(s *sentLayout) { s.Receipts[0].Previous = next.call })
			mutate("wrong tier", func(s *sentLayout) { s.Receipts[0].Tier = string(modelcall.PromptSourceTierHistory) })
			mutate("wrong decision", func(s *sentLayout) { s.Receipts[0].Reason = string(modelcall.ToolProgress) })
			mutate("unrelated source", func(s *sentLayout) { s.Receipts[0].Source = next.Sources[0].ID })
		}
		prev = next
	}
}
