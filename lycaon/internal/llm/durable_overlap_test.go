package llm

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDurableOverlapKeepsEachMarkerOnItsSourceRunes(t *testing.T) {
	const prefix = "雪 before "
	const separator = " after "
	const mask = "[REDACTED]"
	live := liveManagedEvidence()
	retired := live
	retired.Secret = "qualification-retired-value-9834"
	retired.Reference = ""
	broader := secretmatch.HarvestedValue{
		Secret: "outer-" + live.Secret + "-tail", Name: "TOKEN", Container: ".env",
		RuleID: secretmatch.HarvestRuleID, Title: "A value from .env", Source: secretmatch.SourceContainerHarvest,
	}
	matcher := modelScreenMatcher(t)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{live, broader, retired}
	})
	input := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
		Tool: "read", Content: prefix + broader.Secret + separator + retired.Secret,
	}}
	stored, changed := RedactMessageForStorage(context.Background(), matcher, input)
	want := prefix + mask + valueReference + mask + separator + mask
	if !changed || stored.ToolResult.Content != want {
		t.Fatalf("unexpected durable projection %q, changed=%v", stored.ToolResult.Content, changed)
	}
	spans := stored.HostSecretRedaction.SpanList()
	if len(spans) != 4 {
		t.Fatalf("got %d spans, want 4", len(spans))
	}
	offset := len([]rune(prefix))
	for i, evidence := range []secretmatch.HarvestedValue{broader, live, broader, retired} {
		span := spans[i]
		marker, kind := mask, api.RedactionKindSecret
		if i == 1 {
			marker, kind = valueReference, api.RedactionKindManagedReference
		}
		if i == 3 {
			offset += len([]rune(separator))
		}
		if span.Field != "tool_result.content" || span.Start != offset || span.Length != len([]rune(marker)) ||
			markedText(want, span) != marker || span.Kind != kind || string(span.Source) != string(evidence.Source) || span.RuleID != evidence.RuleID {
			t.Fatalf("unexpected marker %d at rune %d: %+v", i, offset, span)
		}
		offset += span.Length
	}
}
