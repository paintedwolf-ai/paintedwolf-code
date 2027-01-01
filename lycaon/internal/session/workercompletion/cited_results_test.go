package workercompletion

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCitedResultsAreTheWorkersEarlierResults(t *testing.T) {
	earlier := []string{"res-1", "res-2"}
	if _, _, err := SettleCitedResults([]string{"res-2"}, earlier, nil); err != nil {
		t.Fatalf("own earlier result refused: %v", err)
	}
	for _, tc := range []struct {
		name        string
		earlier     []string
		wantUnknown []string
	}{
		{"later round", earlier, []string{"res-9"}},
		{"first round", nil, []string{"res-1", "res-9"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := SettleCitedResults([]string{"res-1", "res-9"}, tc.earlier, nil)
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.CompleteLegResultNotEarlier {
				t.Fatalf("err = %v", err)
			}
			if got := reject.Data["unknown_cited_results"].([]string); !slices.Equal(got, tc.wantUnknown) {
				t.Fatalf("unknown = %v, want %v", got, tc.wantUnknown)
			}
			// The fix line branches on this list, so it is present even when empty.
			if got := reject.Data["earlier_results"].([]string); got == nil || len(got) != len(tc.earlier) {
				t.Fatalf("earlier = %#v", got)
			}
		})
	}
}

func TestObservationsOfTheRoundDoNotRefuseTheReport(t *testing.T) {
	round := []api.Message{{EvidenceHandles: []string{"read#4"}, ToolResult: &api.ToolResult{
		ToolCallID: "call-1", Invocation: &api.InvocationReceipt{ID: "receipt-1"}, CommandProgram: &api.CommandProgramReceipt{ID: "program-1"},
	}}}
	results, observed, err := SettleCitedResults([]string{"read#4", "res-1", "call-1", "receipt-1", "program-1"}, []string{"res-1"}, round)
	testutil.FailErr(t, "settle cited results", err)
	if !slices.Equal(results, []string{"res-1"}) || !slices.Equal(observed, []string{"read#4", "call-1", "receipt-1", "program-1"}) {
		t.Fatalf("results = %v, observed = %v", results, observed)
	}
	if _, _, err := SettleCitedResults([]string{"read#4", "read#5", ""}, nil, round); err == nil {
		t.Fatal("a handle that the host never gave was accepted")
	}
}

func TestCitedResultsSurviveTheWire(t *testing.T) {
	report := WorkerCompletionReport{LegStatus: "complete", CitedResults: []string{"res-1"}}
	if got := ReportFromWire(ReportWire(report)).CitedResults; !slices.Equal(got, []string{"res-1"}) {
		t.Fatalf("cited results after wire = %v", got)
	}
	decoded, err := DecodeReport(map[string]any{"leg_status": "complete", "brief": "done", "cited_results": []any{" res-1 ", "res-1"}})
	testutil.FailErr(t, "decode complete_leg args", err)
	if !slices.Equal(decoded.CitedResults, []string{"res-1"}) {
		t.Fatalf("decoded cited results = %v", decoded.CitedResults)
	}
}
