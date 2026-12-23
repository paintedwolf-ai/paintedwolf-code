package execution

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
)

type storedOutcomeTurns struct {
	Turns
	raw       string
	completed time.Time
}

func (s storedOutcomeTurns) LatestCompletedTurnOutcome(context.Context, string) (string, time.Time, error) {
	return s.raw, s.completed, nil
}

func TestRetryStoppedAtReadsOnlyStoredFlags(t *testing.T) {
	completed := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	catalog, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	for _, provider := range catalog.Names() {
		for _, noRetry := range []bool{false, true} {
			for _, toolCut := range []bool{false, true} {
				raw, err := json.Marshal(promptresult.Result{Outcome: promptresult.OutcomeOutputTruncated, OutputTruncated: &promptresult.OutputTruncatedOutcome{
					ProviderID: provider, Model: "fixture", NoAutomaticRetry: noRetry, ToolCallTruncated: toolCut,
				}})
				testutil.FailErr(t, "encode outcome", err)
				got, err := NewJournal(storedOutcomeTurns{raw: string(raw), completed: completed}).RetryStoppedAt(t.Context(), "s")
				testutil.FailErr(t, "read stored outcome", err)
				if got.Equal(completed) != noRetry {
					t.Fatalf("provider %s, no_automatic_retry=%t, tool_call_truncated=%t: stopped at %v", provider, noRetry, toolCut, got)
				}
			}
		}
	}
}
