package messageview

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestPreserveRequestIntentIgnoresCompactionCheckpoints(t *testing.T) {
	original := api.Message{ID: "request", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Original instruction"}
	checkpoint := api.Message{ID: "checkpoint", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, CompactionCheckpoint: true}
	altered := original
	altered.Content = "Shortened"
	got := PreserveRequestIntent([]api.Message{checkpoint, altered}, []api.Message{original, checkpoint})
	if len(got) != 2 || got[1].Content != original.Content || !got[1].ContextPinned {
		t.Fatalf("instruction lost behind checkpoint: %+v", got)
	}
}

func TestPreserveRequestIntentRetainsPromptCacheBreakpoint(t *testing.T) {
	source := api.Message{ID: "request", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Original instruction"}
	assembled := source
	assembled.PromptCacheBreakpoint = api.PromptCacheTierHistory
	got := PreserveRequestIntent([]api.Message{assembled}, []api.Message{source})
	if len(got) != 1 || got[0].PromptCacheBreakpoint != api.PromptCacheTierHistory || !got[0].ContextPinned {
		t.Fatalf("prompt cache breakpoint lost on preserved intent: %+v", got)
	}
}
