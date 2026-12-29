package llm

import (
	"context"
	"net/http"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

func TestSummarizeRetryWithoutFormatPreservesSecretScreenBlock(t *testing.T) {
	calls := 0
	lite := &scriptedUtilityProvider{
		id: "lite",
		completeFn: func(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
			calls++
			if calls == 1 {
				if req.ResponseFormat == nil {
					t.Fatal("first call must request structured response format")
				}
				return nil, &failure.ProviderHTTPError{
					ProviderID: "lite",
					Model:      "lite",
					StatusCode: http.StatusBadRequest,
					Message:    "response_format not supported",
				}
			}
			if req.ResponseFormat != nil {
				t.Fatal("retry call must omit response format")
			}
			return nil, &SecretScreenBlockedError{
				ProviderID: "lite",
				Matches:    []secretmatch.Match{{Kind: "api_key", Label: "API key"}},
			}
		},
	}
	coord := &scriptedUtilityProvider{id: "coord"}
	summarizer := newDualProviderSummarizer(t, lite, coord, UtilityClassRequired)

	ctx := compaction.WithSummaryFormat(t.Context())
	_, err := summarizer.Summarize(ctx, "system", "user", 128)
	if !SecretScreenBlocked(err) {
		t.Fatalf("Summarize error = %v, want SecretScreenBlocked error from retry", err)
	}
	if calls != 2 {
		t.Fatalf("lite calls = %d, want 2", calls)
	}
}
