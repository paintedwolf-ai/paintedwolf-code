package promptsource

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMergePostToolFactsPreservesCodeOnlyFactsAndWinningOrder(t *testing.T) {
	subjA := &api.FeedbackSubject{Kind: "file", ID: "a.go"}
	raised := guidance.ToolResultFacts{}.
		WithFeedback("CODE_A", map[string]any{"raw": "secret"}, subjA)

	// Post replaces CODE_A and also carries an unrelated code-only fact CODE_B
	// (present in Codes with no corresponding Feedback entry).
	post := guidance.ToolResultFacts{
		Codes: []string{"CODE_A", "CODE_B"},
		Feedback: []api.ToolFeedback{
			{Code: "CODE_A", Details: map[string]any{"raw": "[REDACTED]"}, Subject: subjA},
		},
		Rendered: []string{"CODE_A"},
	}.WithReplacedFeedback("CODE_A", subjA)

	merged := mergePostToolFacts(raised, post)
	if !slices.Equal(merged.Codes, []string{"CODE_A", "CODE_B"}) {
		t.Fatalf("merged.Codes = %v, want [CODE_A CODE_B] preserving winning order and code-only B", merged.Codes)
	}
	if merged.PrimaryCode() != "CODE_A" {
		t.Fatalf("PrimaryCode = %q, want CODE_A", merged.PrimaryCode())
	}
	if len(merged.Feedback) != 2 {
		t.Fatalf("expected exactly 2 feedback entries (screened A + code-only B, no duplicate empty A), got %d: %+v", len(merged.Feedback), merged.Feedback)
	}
	if merged.Feedback[0].Code != "CODE_A" || merged.Feedback[0].Details["raw"] != "[REDACTED]" {
		t.Fatalf("CODE_A was not replaced in place with screened details: %+v", merged.Feedback[0])
	}
	if merged.Feedback[1].Code != "CODE_B" {
		t.Fatalf("unrelated code-only fact CODE_B was dropped or reordered: %+v", merged.Feedback[1])
	}
}
