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
