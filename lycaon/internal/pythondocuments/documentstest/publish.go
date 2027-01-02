// Package documentstest makes the staged changes of a program for tests.
package documentstest

import (
	"context"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// Publish makes the staged changes one after another, up to the first that
// fails.
func Publish(ctx context.Context, overlay *pythondocuments.OverlayAdapter) (*pythonruntime.SettlementReport, error) {
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	defer overlay.ClearOverlay()
	changes, err := overlay.SnapshotMutations(ctx)
	if err != nil {
		return report, err
	}
	expected := pythondocuments.ExpectRevisions(overlay.Store(), overlay, changes, nil)
	for _, change := range changes {
		change, landing := expected.Begin(ctx, change)
		made, committed, err := pythondocuments.PublishStagedMutation(ctx, overlay.Store(), overlay, change)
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
