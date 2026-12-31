package modelcall

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestProvenanceMessageDigestTreatsNilAndEmptySlicesIdentically(t *testing.T) {
	nilMsg := api.Message{
		ID:      "m1",
		Role:    api.MessageRoleAssistant,
		Content: "checkpoint persisted.",
	}
	emptyMsg := api.Message{
		ID:          "m1",
		Role:        api.MessageRoleAssistant,
		Content:     "checkpoint persisted.",
		ToolCalls:   []api.ToolCall{},
		ArtifactIDs: []string{},
	}

	nilDigest, nilLen := provenanceMessageDigest(nilMsg)
	emptyDigest, emptyLen := provenanceMessageDigest(emptyMsg)
	if nilDigest != emptyDigest || nilLen != emptyLen {
		t.Fatalf("digest mismatch for nil vs empty slices: (%x, %d) != (%x, %d)", nilDigest, nilLen, emptyDigest, emptyLen)
	}
}
