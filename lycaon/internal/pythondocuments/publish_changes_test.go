package pythondocuments

import (
	"context"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// publishChanges makes the staged changes one after another, up to the first
// that fails.
func publishChanges(ctx context.Context, overlay *OverlayAdapter) (*pythonruntime.SettlementReport, error) {
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	defer overlay.ClearOverlay()
	changes := overlay.SnapshotMutations()
	expected := ExpectRevisions(overlay.Store(), overlay, changes, nil)
	for i, change := range changes {
		change, landing := expected.Begin(ctx, change)
		made, committed, err := PublishStagedMutation(ctx, overlay.Store(), overlay, change)
		report.Published = append(report.Published, made.Published...)
		report.Conflicts = append(report.Conflicts, made.Conflicts...)
		if err != nil {
			report.CleanCompletion, report.PartialFailure, report.PartialFailureError = false, err, err.Error()
			unsavedStart := i
			if len(made.Published) > 0 {
				unsavedStart = i + 1
			}
			for _, rem := range changes[unsavedStart:] {
				report.Unsaved = append(report.Unsaved, rem.Target)
			}
			return report, err
		}
		landing.Folders(ctx)
		landing.Entries(committed, true)
	}
	return report, nil
}
