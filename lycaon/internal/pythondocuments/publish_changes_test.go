package pythondocuments

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

// publishChanges makes the staged changes one after another, up to the first
// that fails.
func publishChanges(ctx context.Context, overlay *OverlayAdapter) (*pythonruntime.SettlementReport, error) {
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	defer overlay.ClearOverlay()
	changes, err := overlay.SnapshotMutations(ctx)
	if err != nil {
		return report, err
	}
	expected := ExpectRevisions(overlay.Store(), overlay, changes, nil)
	for _, change := range changes {
		change, landing := expected.Begin(ctx, change)
		made, committed, err := PublishStagedMutation(ctx, overlay.Store(), overlay, change)
		report.Published = append(report.Published, made.Published...)
		report.Conflicts = append(report.Conflicts, made.Conflicts...)
		if err != nil {
			report.CleanCompletion, report.PartialFailure, report.PartialFailureError = false, err, err.Error()
			return report, err
		}
		landing.Folders(ctx)
		landing.Entries(committed, true)
	}
	return report, nil
}

func stagedChanges(t *testing.T, overlay *OverlayAdapter) []StagedFileMutation {
	t.Helper()
	changes, err := overlay.SnapshotMutations(t.Context())
	testutil.FailErr(t, "order the staged changes", err)
	return changes
}
