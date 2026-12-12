package api_test

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerResultStatusReactable(t *testing.T) {
	if !api.WorkerResultStatusReactable("") || !api.WorkerResultStatusReactable(" partial ") {
		t.Fatal("empty and padded reactable statuses must wake")
	}
	if api.WorkerResultStatusReactable("running") {
		t.Fatal("a status outside the vocabulary must not wake")
	}
	for _, status := range api.AllWorkerSummaryStatusValues() {
		if api.WorkerResultStatusReactable(string(status)) != status.IsReactable() {
			t.Fatalf("status %q wakes against its declared group", status)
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
