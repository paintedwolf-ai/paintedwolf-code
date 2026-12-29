package openaicompat

import (
	"encoding/json"
	"testing"
)

func TestReasoningDetailAccumulatorMergesByIndex(t *testing.T) {
	acc := newReasoningDetailAccumulator()
	added1 := acc.merge([]reasoningDetailDelta{
		{Type: "reasoning.text", Text: "Step 1...", Index: 0, Format: "moonshot-v1"},
		{Type: "reasoning.text", Text: "Other", Index: 1},
	})
	// A later chunk on the same index continues that block, and the signature
	// only lands on the closing chunk.
	added2 := acc.merge([]reasoningDetailDelta{
		{Text: " Step 2...", Index: 0, Signature: "sig"},
	})
	if added1 != "Step 1...Other" || added2 != " Step 2..." {
		t.Fatalf("merge added = (%q, %q), want (%q, %q)", added1, added2, "Step 1...Other", " Step 2...")
	}

	details := acc.details()
	if len(details) != 2 {
		t.Fatalf("details = %d want 2 blocks", len(details))
	}
	var first, second reasoningDetailDelta
	if err := json.Unmarshal(details[0], &first); err != nil {
		t.Fatalf("unmarshal details[0]: %v", err)
	}
	if err := json.Unmarshal(details[1], &second); err != nil {
		t.Fatalf("unmarshal details[1]: %v", err)
	}
	if first.Text != "Step 1... Step 2..." {
		t.Fatalf("details[0].Text = %q want the concatenation", first.Text)
	}
	if first.Signature != "sig" {
		t.Fatalf("signature = %q — a later empty chunk overwrote it", first.Signature)
	}
	if first.Type != "reasoning.text" || first.Format != "moonshot-v1" {
		t.Fatalf("identity fields lost: %+v", first)
	}
	if second.Text != "Other" || second.Index != 1 {
		t.Fatalf("details[1] = %+v, want index 1 text %q", second, "Other")
	}
}

// Blocks arrive out of order across chunks; index restores the sequence the
// signature was computed over.
func TestReasoningDetailAccumulatorOrdersByIndex(t *testing.T) {
	acc := newReasoningDetailAccumulator()
	added1 := acc.merge([]reasoningDetailDelta{{Text: "second", Index: 1}})
	added2 := acc.merge([]reasoningDetailDelta{{Text: "first", Index: 0}})
	if added1 != "second" || added2 != "first" {
		t.Fatalf("merge added = (%q, %q), want (%q, %q)", added1, added2, "second", "first")
	}
	details := acc.details()
	if len(details) != 2 {
		t.Fatalf("details = %d want 2 blocks", len(details))
	}
	var d0, d1 reasoningDetailDelta
	if err := json.Unmarshal(details[0], &d0); err != nil {
		t.Fatalf("unmarshal details[0]: %v", err)
	}
	if err := json.Unmarshal(details[1], &d1); err != nil {
		t.Fatalf("unmarshal details[1]: %v", err)
	}
	if d0.Index != 0 || d0.Text != "first" || d1.Index != 1 || d1.Text != "second" {
		t.Fatalf("details = [%+v, %+v], want index-ordered [first, second]", d0, d1)
	}
}
