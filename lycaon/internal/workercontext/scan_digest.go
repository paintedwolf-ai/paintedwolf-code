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
)

func attachWorkerScanDigest(ctx context.Context, out inject.WorkerLegContext, projectDir, workflowRunID string, list scan.WorkerScanLister) (inject.WorkerLegContext, error) {
	if list == nil || strings.TrimSpace(projectDir) == "" {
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
	var lines []string
	var err error
	if workflowRunID = strings.TrimSpace(workflowRunID); workflowRunID != "" {
		lines, err = scan.WorkflowWorkerScanDigest(ctx, list, workflowRunID)
	} else {
		lines, err = scan.WorkerScanDigest(ctx, list, projectDir)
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
