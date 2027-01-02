package modelinfo

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
)

func TestNewCatalogSnapshotDeepCopiesReasoningMarkers(t *testing.T) {
	markers := &ReasoningMarkers{Open: "<thought>", Close: "</thought>"}
	snap := NewCatalogSnapshot(nil, []ThinkingRule{{
		Models:           []string{"m1"},
		Style:            string(ThinkStyleEffortLevels),
		ReasoningMarkers: markers,
	}}, nil)

	markers.Open = "<mutated>"
	markers.Close = "</mutated>"

	rule, ok := snap.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "m1")
	if !ok || rule.ReasoningMarkers == nil {
		t.Fatalf("expected thinking rule with markers, got ok=%v rule=%+v", ok, rule)
	}
	if rule.ReasoningMarkers.Open != "<thought>" || rule.ReasoningMarkers.Close != "</thought>" {
		t.Fatalf("ReasoningMarkers mutated through shared pointer: %+v", rule.ReasoningMarkers)
	}
}
