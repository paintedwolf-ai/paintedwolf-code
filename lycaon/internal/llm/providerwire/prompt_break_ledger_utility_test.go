package providerwire

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Successive compaction pages in one session are new requests, not edits of
// a cached conversation: the ledger must not report an unattributed history
// edit for the second page under either cache style.
func TestSecondCompactionPageIsNotAnUnattributedHistoryEdit(t *testing.T) {
	for _, mode := range []providerprofile.PromptCacheStyle{providerprofile.PromptCacheExplicitBreakpoints, providerprofile.PromptCacheAutomaticPrefix} {
		t.Run(string(mode), func(t *testing.T) {
			tracker := &promptCacheHitTracker{}
			policy := providerprofile.PromptCachePolicy{Mode: mode}
			debug := modelcall.RequestDebug{SessionID: "s-compaction", Purpose: "compaction", ProducerKind: modelcall.ProducerCompactionInitial}
			scope := PromptCacheScope("anthropic", "claude-sonnet", debug)
			page := func(text string) modelcall.CompletionRequest {
				return modelcall.CompletionRequest{
					Model: "claude-sonnet",
					Debug: debug,
					Messages: []api.Message{
						{Role: api.MessageRoleSystem, Content: "Summarize the transcript page."},
						{Role: api.MessageRoleUser, Content: text},
					},
				}
			}
			t0 := time.Unix(9000, 0)
			first := tracker.note(scope, page("page one rows"), policy, modelcall.TokenUsage{Present: true, PromptTokens: 900, CacheCreationInputTokens: 900}, t0, t0.Add(time.Second), false)
			testutil.FailErr(t, "validate first page", ValidateBreakLedger(first))
			second := tracker.note(scope, page("page two rows"), policy, modelcall.TokenUsage{Present: true, PromptTokens: 950, CacheReadInputTokens: 100, CacheCreationInputTokens: 850}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
			testutil.FailErr(t, "validate second page", ValidateBreakLedger(second))
			if second.UnattributedEdits != 0 {
				t.Fatalf("second compaction page reported unattributed edits: %+v", second.SemanticChanges)
			}
		})
	}
}
