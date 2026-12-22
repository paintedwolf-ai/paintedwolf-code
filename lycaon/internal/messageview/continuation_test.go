package messageview

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestIsCompactionSummary(t *testing.T) {
	summary := api.MessageContentPart{Source: "compaction_summary", Content: "Earlier work"}
	quote := api.MessageContentPart{Source: "assistant", Content: "compaction_summary"}
	for _, tc := range []struct {
		name  string
		parts []api.MessageContentPart
		want  bool
	}{
		{name: "stored_part", parts: []api.MessageContentPart{summary}, want: true},
		{name: "ordinary_quote", parts: []api.MessageContentPart{quote}},
		{name: "multiple_parts", parts: []api.MessageContentPart{quote, summary}},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCompactionSummary(tc.parts); got != tc.want {
				t.Fatalf("IsCompactionSummary(%+v) = %t, want %t", tc.parts, got, tc.want)
			}
		})
	}
}
