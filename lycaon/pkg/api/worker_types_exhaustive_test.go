package api_test

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerTaskOverlayOpenExhaustiveAndRefusesUnknown(t *testing.T) {
	t.Parallel()

	statuses := []api.WorkerMergeStatus{
		"",
		api.WorkerMergeStatusPending,
		api.WorkerMergeStatusApplying,
		api.WorkerMergeStatusMerged,
		api.WorkerMergeStatusRebasing,
		api.WorkerMergeStatusOrphaned,
		api.WorkerMergeStatusRejected,
		api.WorkerMergeStatusAborted,
	}
	for _, status := range statuses {
		if err := api.ValidateWorkerMergeStatus(status); err != nil {
			t.Fatalf("ValidateWorkerMergeStatus(%q) = %v, want nil", status, err)
		}
		want := status == api.WorkerMergeStatusPending ||
			status == api.WorkerMergeStatusApplying ||
			status == api.WorkerMergeStatusRebasing
		got := api.WorkerTaskOverlayOpen(&api.WorkerTask{
			Status:      api.WorkerStatusComplete,
			MergeStatus: status,
		})
		if got != want {
			t.Fatalf("WorkerTaskOverlayOpen(%q) = %v, want %v", status, got, want)
		}
	}

	unknown := api.WorkerMergeStatus("unknown_merge_status")
	if err := api.ValidateWorkerMergeStatus(unknown); err == nil {
		t.Fatal("ValidateWorkerMergeStatus accepted unknown merge status; expected error")
	}
	if !api.WorkerTaskOverlayOpen(&api.WorkerTask{
		Status:      api.WorkerStatusComplete,
		MergeStatus: unknown,
	}) {
		t.Fatal("WorkerTaskOverlayOpen returned false for unknown merge status; expected fail-closed true")
	}
}

func TestChangedPathSummaryEmptyAndClone(t *testing.T) {
	t.Parallel()

	if !(api.ChangedPathSummary{}).Empty() {
		t.Fatal("zero ChangedPathSummary must be empty")
	}
	orig := api.ChangedPathSummary{
		Files:  2,
		Groups: []api.ChangedPathGroup{{Segment: "src", Files: 2, InScope: 1}},
		Sample: []string{"src/a.go", "src/b.go"},
	}
	if orig.Empty() {
		t.Fatal("non-zero ChangedPathSummary must not be empty")
	}
	cp := orig.Clone()
	cp.Sample[0] = "mutated"
	cp.Groups[0].Segment = "mutated"
	if orig.Sample[0] != "src/a.go" || orig.Groups[0].Segment != "src" {
		t.Fatal("Clone shared slice backing array")
	}
}
