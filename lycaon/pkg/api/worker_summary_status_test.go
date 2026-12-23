package api_test

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// A worker carries on exactly when a next round was admitted and not refused.
func TestWorkerCarriesOnOnlyIntoAnAdmittedRound(t *testing.T) {
	for _, round := range []int{0, 1, 2} {
		for _, refused := range append(api.AllWorkerRoundNextRefusedValues(), "") {
			if got, want := api.WorkerCarriesOn(round, refused), round > 0 && refused == ""; got != want {
				t.Fatalf("next round %d refused %q: carries on = %v", round, refused, got)
			}
		}
	}
}

func TestWorkerResultDeclaresOnlySettlementStatuses(t *testing.T) {
	settlement := map[string]bool{}
	for _, status := range api.AllWorkerSummaryStatusValues() {
		settlement[string(status)] = true
	}
	inputs := []string{"", "unrecognized", " complete"}
	for _, status := range api.AllWorkerStatusValues() {
		inputs = append(inputs, string(status))
	}
	for status := range settlement {
		inputs = append(inputs, status)
	}
	for _, input := range inputs {
		got, ok := api.WorkerResult{Status: input}.DeclaredStatus()
		if ok != settlement[input] || (ok && string(got) != input) || (!ok && got != "") {
			t.Errorf("DeclaredStatus(%q) = %q, %v", input, got, ok)
		}
	}
}
