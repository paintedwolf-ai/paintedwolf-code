package workercontext

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/bundledhint"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerScans binds the scan reader to the worker's current invocation scope.
type WorkerScans func(context.Context, *api.Session) (scan.WorkerScanLister, error)

func attachWorkerScanDigest(ctx context.Context, out inject.WorkerLegContext, sess *api.Session, workflowRunID string, bind WorkerScans) (inject.WorkerLegContext, error) {
	if bind == nil || strings.TrimSpace(sess.WorkspacePath) == "" {
		return out, nil
	}
	var readers []string
	for _, name := range toolcontract.ScanInspectionTools() {
		if slices.Contains(out.LegTools, name) {
			readers = append(readers, name)
		}
	}
	if len(readers) == 0 {
		return out, nil
	}
	list, err := bind(ctx, sess)
	if err != nil || list == nil {
		return out, err
	}
	var lines []string
	if workflowRunID = strings.TrimSpace(workflowRunID); workflowRunID != "" {
		lines, err = scan.WorkflowWorkerScanDigest(ctx, list, workflowRunID)
	} else {
		lines, err = scan.WorkerScanDigest(ctx, list, sess.WorkspacePath)
	}
	if err != nil || len(lines) == 0 {
		return out, err
	}
	heading := bundledhint.Message(ctx, policycode.ScanWorkerEvidence.String(), map[string]any{
		"scan_inspection_tools": strings.Join(readers, ", "),
	})
	out.ScanDigest = append([]string{heading}, lines...)
	return out, nil
}
