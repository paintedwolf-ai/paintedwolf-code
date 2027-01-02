package history

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestFittedMessageAndCanonicalRowDigestTreatNilAndEmptySlicesIdentically(t *testing.T) {
	nilMsg := api.Message{
		ID:      "m1",
		Ord:     324,
		Role:    api.MessageRoleAssistant,
		Content: "checkpoint persisted.",
	}
	emptyMsg := api.Message{
		ID:           "m1",
		Ord:          324,
		Role:         api.MessageRoleAssistant,
		Content:      "checkpoint persisted.",
		ContentParts: []api.MessageContentPart{},
		ToolCalls:    []api.ToolCall{},
		ArtifactIDs:  []string{},
	}

	nilFitted, nilLen := fittedMessageDigest(nilMsg)
	emptyFitted, emptyLen := fittedMessageDigest(emptyMsg)
	if nilFitted != emptyFitted || nilLen != emptyLen {
		t.Fatalf("fittedMessageDigest mismatch for nil vs empty slices: (%x, %d) != (%x, %d)", nilFitted, nilLen, emptyFitted, emptyLen)
	}

	nilCanon, err := CanonicalRowDigest(nilMsg)
	if err != nil {
		t.Fatalf("CanonicalRowDigest(nilMsg): %v", err)
	}
	emptyCanon, err := CanonicalRowDigest(emptyMsg)
	if err != nil {
		t.Fatalf("CanonicalRowDigest(emptyMsg): %v", err)
	}
	if nilCanon != emptyCanon {
		t.Fatalf("CanonicalRowDigest mismatch for nil vs empty slices: %x != %x", nilCanon, emptyCanon)
	}
}
