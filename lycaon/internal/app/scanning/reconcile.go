package scanning

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

// BindMovedFiles binds finished scans to running workflow runs whose file moves
// match. A stored run that cannot be read is left out; trying again would not
// make it readable.
func BindMovedFiles(ctx context.Context, store *scan.SQLStore, running func(context.Context) ([]api.WorkflowRun, error), completed api.CodeScan) error {
	if store == nil || completed.Status != api.CodeScanStatusComplete {
		return nil
	}
	runs, err := running(ctx)
	unread, fault := bootrecovery.SplitItems(err)
	if fault != nil {
		return fault
	}
	for _, run := range unread {
		slog.WarnContext(ctx, "scan not offered to an unreadable workflow run", "scan_id", completed.ID, "workflow_run_id", run.ID, "error", run.Err)
	}
	var errs []error
	for _, run := range runs {
		bound, err := store.Reads.ListByWorkflowRunID(ctx, run.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if len(bound) == 0 || !scan.ClosesMovedFiles(bound, completed) {
			continue
		}
		if err := store.Runs.BindWorkflowRun(ctx, completed.ID, run.ID); err != nil {
			errs = append(errs, fmt.Errorf("bind scan %s to run %s: %w", completed.ID, run.ID, err))
		}
	}
	return errors.Join(errs...)
}

// ReconcileTerminals notifies the workflow layer of terminal scan obligations.
func ReconcileTerminals(ctx context.Context, store *scan.SQLStore, scanID string, recordTerminal func(context.Context, string, string) error) error {
	if store == nil || recordTerminal == nil {
		return nil
	}
	bindings, err := store.Runs.PendingTerminalWorkflowBindings(ctx, scanID, 256)
	if err != nil {
		return err
	}
	var errs []error
	for _, binding := range bindings {
		if err := recordTerminal(ctx, binding.WorkflowRunID, scan.WorkflowObligationKind); err != nil {
			errs = append(errs, fmt.Errorf("scan %s workflow %s: %w", binding.ScanID, binding.WorkflowRunID, err))
			continue
		}
		if err := store.Runs.MarkWorkflowTerminalNotified(ctx, binding.ScanID, binding.WorkflowRunID); err != nil {
			errs = append(errs, fmt.Errorf("acknowledge scan %s workflow %s: %w", binding.ScanID, binding.WorkflowRunID, err))
		}
	}
	return errors.Join(errs...)
}
