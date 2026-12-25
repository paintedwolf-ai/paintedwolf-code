package toolapi

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

const toolScanCompare = "scan_compare"

// FormatCompareReject maps CompareReject to a structured reject block for the model.
func FormatCompareReject(err error, formatter *guidance.StaticRejectFormatter) error {
	if err == nil {
		return nil
	}
	var reject *scanbase.CompareReject
	if !errors.As(err, &reject) || reject == nil || reject.Code.IsZero() {
		return err
	}
	return toolrejection.FormatDecisionReject(reject.Code, reject.Data, formatter)
}

func runScanCompare(
	ctx context.Context,
	args map[string]any,
	tctx tools.ToolContext,
	coord scanbase.ScanCoordinator,
	rejectFmt *guidance.StaticRejectFormatter,
) (string, error) {
	projectDir := strings.TrimSpace(tctx.ActiveRootPath())
	if projectDir == "" {
		return "", fmt.Errorf("session has no project_dir")
	}
	oldScanID := strings.TrimSpace(drilldownStringArg(args, "old_scan_id"))
	newScanID := strings.TrimSpace(drilldownStringArg(args, "new_scan_id"))
	if newScanID == "" {
		return "", fmt.Errorf("new_scan_id is required")
	}
	resolvedNew, err := scanbase.ResolveProjectScanID(ctx, coord, projectDir, newScanID)
	if err != nil {
		return "", err
	}
	if resolvedNew == "" {
		return "", FormatCompareReject(&scanbase.CompareReject{Code: policycode.ScanCompareNewNotFound}, rejectFmt)
	}
	if err := assertScanInSessionProject(ctx, coord, projectDir, resolvedNew, policycode.ScanCompareNewNotFound); err != nil {
		return "", FormatCompareReject(err, rejectFmt)
	}
	if oldScanID != "" {
		resolvedOldExplicit, err := scanbase.ResolveProjectScanID(ctx, coord, projectDir, oldScanID)
		if err != nil {
			return "", err
		}
		if resolvedOldExplicit == "" {
			return "", FormatCompareReject(&scanbase.CompareReject{Code: policycode.ScanCompareOldNotFound}, rejectFmt)
		}
		oldScanID = resolvedOldExplicit
	}
	resolvedOld, err := scanbase.ResolveCompareBaseline(ctx, coord, oldScanID, resolvedNew)
	if err != nil {
		return "", FormatCompareReject(err, rejectFmt)
	}
	if err := assertScanInSessionProject(ctx, coord, projectDir, resolvedOld, policycode.ScanCompareOldNotFound); err != nil {
		return "", FormatCompareReject(err, rejectFmt)
	}
	resp, err := coord.Compare(ctx, resolvedOld, resolvedNew)
	if err != nil {
		return "", FormatCompareReject(err, rejectFmt)
	}
	left := scanDisplaySubject(ctx, tctx, coord, []string{resolvedOld})
	right := scanDisplaySubject(ctx, tctx, coord, []string{resolvedNew})
	if left != "" && right != "" {
		tctx.SetDisplaySubject(left + " → " + right)
	}
	out, err := marshalDrilldownJSON(resp)
	if err != nil {
		return "", err
	}
	// Only complete scans can be compared.
	for _, id := range []string{resolvedOld, resolvedNew} {
		showScanEnd(tctx.Effects.Out, id, api.CodeScanStatusComplete)
	}
	return out, nil
}

func assertScanInSessionProject(ctx context.Context, coord scanbase.ScanCoordinator, sessionDir string, scanID string, notFoundCode policycode.Code) error {
	canonical, err := scanbase.CanonicalPath(sessionDir)
	if err != nil {
		return err
	}
	rec, err := coord.Get(ctx, scanID)
	if err != nil {
		return err
	}
	if rec == nil {
		return &scanbase.CompareReject{Code: notFoundCode}
	}
	if rec.CanonicalPath != canonical {
		return &scanbase.CompareReject{Code: policycode.ScanCompareProjectMismatch}
	}
	return nil
}
