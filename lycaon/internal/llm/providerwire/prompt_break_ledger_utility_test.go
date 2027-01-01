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

// A settled answer joins behind rows with a higher ord. That adds to what was
// sent; the same row in front of them changes it, and needs a receipt.
func TestBreakLedgerJudgesAnAddedRowByItsPlace(t *testing.T) {
	row := func(id string, ord int64) api.Message {
		return api.Message{ID: id, Ord: ord, Role: api.MessageRoleAssistant, Content: id}
	}
	user, feedback, answer, result := row("user", 1), row("feedback", 3), row("answer", 2), row("result", 4)
	for name, tc := range map[string]struct {
		sent         []api.Message
		unattributed int
	}{
		"behind": {sent: []api.Message{user, feedback, answer, result}},
		"before": {sent: []api.Message{user, answer, feedback, result}, unattributed: 1},
	} {
		t.Run(name, func(t *testing.T) {
			tracker := &promptCacheHitTracker{}
			policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
			debug := modelcall.RequestDebug{SessionID: "s-answer", Purpose: "chat"}
			scope := PromptCacheScope("mock", "mock", debug)
			usage := modelcall.TokenUsage{Present: true, PromptTokens: 100}
			send := func(at time.Time, messages []api.Message) int {
				messages[len(messages)-1].PromptCacheBreakpoint = api.PromptCacheTierHistory
				req := modelcall.CompletionRequest{Model: "mock", Debug: debug, Messages: messages}
				return tracker.note(scope, req, policy, usage, at, at.Add(time.Second), false).UnattributedEdits
			}
			start := time.Unix(9000, 0)
			send(start, []api.Message{user, feedback})
			if got := send(start.Add(2*time.Second), tc.sent); got != tc.unattributed {
				t.Fatalf("unattributed edits = %d, want %d", got, tc.unattributed)
			}
		})
	}
}
