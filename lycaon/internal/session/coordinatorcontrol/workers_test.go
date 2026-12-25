package coordinatorcontrol

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRoundNoticeIsAddressedByRoundProvenance(t *testing.T) {
	prov := func(_ context.Context, jobID string) (string, int64, string, int64, bool, error) {
		switch jobID {
		case "job-4":
			return "builder", 4, "work-auth", 9, true, nil
		case "job-locked":
			return "builder", 4, "work-auth", 9, true, errors.New("locked")
		}
		return "", 0, "", 0, false, nil
	}
	w := &Workers{RoundProvenance: prov}
	got, err := w.addressed(t.Context(), kick.WorkerRoundNoticeFacts{JobID: "job-4"})
	testutil.FailErr(t, "address the notice", err)
	if got.Worker != "builder" || got.RoundOrdinal != 4 || got.WorkflowWorkID != "work-auth" || got.LatestMessageSeq != 9 {
		t.Fatalf("provenance facts = %+v", got)
	}
	kept, err := w.addressed(t.Context(), kick.WorkerRoundNoticeFacts{JobID: "job-4", WorkflowWorkID: "work-own"})
	testutil.FailErr(t, "address a workflow's notice", err)
	if kept.WorkflowWorkID != "work-own" {
		t.Fatalf("workflow work id = %q, want the notice's own", kept.WorkflowWorkID)
	}
	if none, err := w.addressed(t.Context(), kick.WorkerRoundNoticeFacts{JobID: "job-none"}); err != nil || none.Worker != "" || none.LatestMessageSeq != 0 {
		t.Fatalf("facts of an unknown job = %+v, %v, want none", none, err)
	}
	// A round that cannot be read would be recorded as another one.
	if _, err := w.addressed(t.Context(), kick.WorkerRoundNoticeFacts{JobID: "job-locked"}); err == nil {
		t.Fatal("a notice was addressed without its round")
	}
	if none, err := (&Workers{}).addressed(t.Context(), kick.WorkerRoundNoticeFacts{JobID: "job-4"}); err != nil || none.Worker != "" {
		t.Fatalf("facts without a provenance source = %+v, %v", none, err)
	}
}
