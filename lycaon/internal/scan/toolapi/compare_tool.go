package toolapi

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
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

func sessionProjectDirs(tctx tools.ToolContext) []string {
	dirs := make([]string, 0, len(tctx.Source.Roots))
	for _, root := range tctx.Source.Roots {
		if root.Outside || strings.TrimSpace(root.Path) == "" {
			continue
		}
		dirs = append(dirs, root.Path)
	}
	if len(dirs) == 0 {
		if active := strings.TrimSpace(tctx.ActiveRootPath()); active != "" {
			dirs = append(dirs, active)
		}
	}
	return dirs
}

func (v ResultViews) runScanCompare(
	ctx context.Context,
	args map[string]any,
	tctx tools.ToolContext,
	coord scanbase.ScanCoordinator,
	rejectFmt *guidance.StaticRejectFormatter,
) (string, error) {
	projectDirs := sessionProjectDirs(tctx)
	if len(projectDirs) == 0 {
		return "", fmt.Errorf("session has no project_dir")
	}
	scope, err := v.resolveCallerScope(ctx, tctx)
	if err != nil {
		return "", err
	}
	oldScanID := strings.TrimSpace(drilldownStringArg(args, "old_scan_id"))
	newScanID := strings.TrimSpace(drilldownStringArg(args, "new_scan_id"))
	if newScanID == "" {
		return "", fmt.Errorf("new_scan_id is required")
	}
	resolvedNew, err := scanbase.ResolveProjectScanID(ctx, coord, projectDirs, newScanID)
	if err != nil {
		if errors.Is(err, scanbase.ErrAmbiguousScanID) {
			return "", fmt.Errorf("new_scan_id: %w", err)
		}
		return "", err
	}
	if resolvedNew == "" {
		return "", FormatCompareReject(&scanbase.CompareReject{Code: policycode.ScanCompareNewNotFound}, rejectFmt)
	}
	if err := assertScanInSessionProject(ctx, coord, projectDirs, resolvedNew, policycode.ScanCompareNewNotFound); err != nil {
		return "", FormatCompareReject(err, rejectFmt)
	}
	if oldScanID != "" {
		resolvedOldExplicit, err := scanbase.ResolveProjectScanID(ctx, coord, projectDirs, oldScanID)
		if err != nil {
			if errors.Is(err, scanbase.ErrAmbiguousScanID) {
				return "", fmt.Errorf("old_scan_id: %w", err)
			}
			return "", err
		}
		if resolvedOldExplicit == "" {
			return "", FormatCompareReject(&scanbase.CompareReject{Code: policycode.ScanCompareOldNotFound}, rejectFmt)
		}
		oldScanID = resolvedOldExplicit
	}
	var (
		compareFolder AuthorizedFolder
		newRec        *api.CodeScan
		oldRec        *api.CodeScan
		visible       scanbase.ScanVisible
	)
	if scope.Enforced {
		newRec, err = coord.Get(ctx, resolvedNew)
		if err != nil {
			return "", err
		}
		folder, allowed, err := scope.AuthorizeScan(ctx, v.FullPasses, newRec)
		if err != nil {
			return "", err
		}
		if !allowed {
			return "", FormatCompareReject(&scanbase.CompareReject{Code: policycode.ScanCompareProjectMismatch}, rejectFmt)
		}
		compareFolder = folder
		visible = func(ctx context.Context, candidate api.CodeScan) (bool, error) {
			_, ok, err := scope.AuthorizeScan(ctx, v.FullPasses, &candidate)
			return ok, err
		}
	}
	resolvedOld, err := scanbase.ResolveCompareBaseline(ctx, coord, oldScanID, resolvedNew, visible)
	if err != nil {
		return "", FormatCompareReject(err, rejectFmt)
	}
	if err := assertScanInSessionProject(ctx, coord, projectDirs, resolvedOld, policycode.ScanCompareOldNotFound); err != nil {
		return "", FormatCompareReject(err, rejectFmt)
	}
	if scope.Enforced {
		oldRec, err = coord.Get(ctx, resolvedOld)
		if err != nil {
			return "", err
		}
		_, oldAllowed, err := scope.AuthorizeScan(ctx, v.FullPasses, oldRec)
		if err != nil {
			return "", err
		}
		if !oldAllowed {
			return "", FormatCompareReject(&scanbase.CompareReject{Code: policycode.ScanCompareProjectMismatch}, rejectFmt)
		}
	}
	var compareScope *scanfindings.InventoryScope
	if scope.Enforced {
		inv := compareFolder.Inventory
		compareScope = &inv
	}
	oldArg := api.CodeScan{ID: resolvedOld}
	if oldRec != nil {
		oldArg = *oldRec
	}
	newArg := api.CodeScan{ID: resolvedNew}
	if newRec != nil {
		newArg = *newRec
	}
	resp, _, err := scanbase.CompareScoped(ctx, coord, oldArg, newArg, compareScope)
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

func assertScanInSessionProject(ctx context.Context, coord scanbase.ScanCoordinator, projectDirs []string, scanID string, notFoundCode policycode.Code) error {
	allowed := make(map[string]struct{}, len(projectDirs))
	for _, dir := range projectDirs {
		canonical, err := scanbase.CanonicalPath(dir)
		if err != nil {
			return err
		}
		allowed[canonical] = struct{}{}
	}
	rec, err := coord.Get(ctx, scanID)
	if err != nil {
		return err
	}
	if rec == nil {
		return &scanbase.CompareReject{Code: notFoundCode}
	}
	if _, ok := allowed[rec.CanonicalPath]; !ok {
		return &scanbase.CompareReject{Code: policycode.ScanCompareProjectMismatch}
	}
	return nil
}
