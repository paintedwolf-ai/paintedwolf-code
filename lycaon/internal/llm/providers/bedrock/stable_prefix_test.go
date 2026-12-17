package bedrock

import (
	"slices"
	"testing"
	"time"

	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// Spare Converse checkpoints go to the durable history heads within the
// catalog's slot count, and only to heads whose prefix the bridge caches.
func TestBedrockStablePrefixHeadsTakeSpareCheckpoints(t *testing.T) {
	const model = "anthropic.claude-sonnet-4-6-v1:0"
	msgs := []api.Message{
		{ID: "system", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "opening", Role: api.MessageRoleUser, Content: "opening"},
		{ID: "checkpoint", Role: api.MessageRoleUser, Content: "checkpoint", CompactionCheckpoint: true},
		{ID: "summary", Role: api.MessageRoleAssistant, Content: "summary", ContentParts: []api.MessageContentPart{{Source: messageview.CompactionSummarySource}}},
		{ID: messageview.HistoryCoverageNoticeID, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "gap"},
		{ID: "recent", Role: api.MessageRoleAssistant, Content: "recent", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		{ID: "tail", Role: api.MessageRoleSystem, Content: "tail"},
	}
	for _, tc := range []struct {
		slots, maxPrefix int
		want             []string
	}{
		{slots: 4, want: []string{"checkpoint", "summary", "recent"}},
		{slots: 3, want: []string{"summary", "recent"}},
		{slots: 2, want: []string{"recent"}},
		{slots: 4, maxPrefix: 1, want: []string{"recent"}},
	} {
		policy := providerprofile.PromptCachePolicy{
			Mode:     providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{Standing: providerprofile.CacheDuration(time.Hour), History: providerprofile.CacheDuration(5 * time.Minute)},
			Bridge: providerprofile.PromptCacheBridge{
				MaxSlots: tc.slots, Lookback: 20, CollapseToolRuns: true,
				MinPrefixTokens: providerprofile.PrefixMinimum{Tokens: 1}, MaxPrefixTokens: tc.maxPrefix,
			},
		}
		req := modelcall.CompletionRequest{Model: model, Messages: msgs, ControlCapture: &modelcall.RequestControlCapture{}}
		in := New("route", "us-east-1", "", []modelinfo.Entry{{ID: model}}).WithPromptCache(policy).buildConverseInputWithProvenance(&req, model)
		if _, ok := in.System[len(in.System)-1].(*brtypes.SystemContentBlockMemberCachePoint); !ok {
			t.Fatalf("slots=%d: lost the standing checkpoint", tc.slots)
		}
		var marked []string
		for _, message := range in.Messages {
			for i, block := range message.Content {
				point, ok := block.(*brtypes.ContentBlockMemberCachePoint)
				if !ok {
					continue
				}
				if point.Value.Ttl != brtypes.CacheTTLFiveMinutes {
					t.Fatalf("slots=%d: history checkpoint ttl %q", tc.slots, point.Value.Ttl)
				}
				marked = append(marked, message.Content[i-1].(*brtypes.ContentBlockMemberText).Value)
			}
		}
		if !slices.Equal(marked, tc.want) {
			t.Fatalf("slots=%d max_prefix=%d: marked %v, want %v", tc.slots, tc.maxPrefix, marked, tc.want)
		}
		if _, id, count, ok := req.ControlCapture.LastEmittedHistoryBoundary(); !ok || id != "recent" || count != len(marked) {
			t.Fatalf("slots=%d: boundary %q count %d, rendered %v", tc.slots, id, count, marked)
		}
	}
}
