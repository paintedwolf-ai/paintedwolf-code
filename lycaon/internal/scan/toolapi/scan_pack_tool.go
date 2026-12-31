package toolapi

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	defaultScanPackWait = 10 * time.Minute
	maxScanPackWait     = 30 * time.Minute
)

func (v ResultViews) runScanPack(
	ctx context.Context,
	args map[string]any,
	tctx tools.ToolContext,
	coord scanbase.ScanCoordinator,
	scannerReg scanbase.CodeScannerRegistry,
	full scanbase.FullScanRequester,
	rejectFmt *guidance.StaticRejectFormatter,
	secStore *settings.SecurityScannersStore,
) (string, error) {
	if securityScannersOff(secStore) {
		return "", securityDisabledReject(rejectFmt)
	}
	scope, err := v.resolveCallerScope(ctx, tctx)
	if err != nil {
		return "", err
	}
	folders, err := resolveScanPaths(ctx, args, tctx, scope)
	if err != nil {
		return "", err
	}
	var categories []api.ScanCategory
	var faults []string
	for i := range folders {
		var fault string
		categories, fault, err = folders[i].selectScanners(ctx, scannerReg, args["categories"], rejectFmt)
		if err != nil {
			return "", err
		}
		if fault != "" {
			faults = append(faults, fault)
		}
	}
	completion, _ := args["completion"].(string)
	waits := strings.TrimSpace(completion) == "summary"
	options := ReceiptOptions{scope: scope, selectionFault: strings.Join(faults, "\n")}
	sessionID := strings.TrimSpace(tctx.Identity.SessionID)
	if len(folders[0].paths) > 0 {
		ids, err := enqueuePathScanPack(ctx, coord, folders, sessionID)
		if err != nil {
			return "", err
		}
		if len(ids) > 0 && tctx.Effects.Out != nil {
			tctx.Effects.Out.OwnerRef = ids[0]
		}
		if !waits {
			return v.scanPackReceipt(ctx, ids, options)
		}
		return v.waitForScanPackReceipt(ctx, ids, options, scanPackWaitDuration(args["timeout_ms"]))
	}
	pass, err := full.RequestFull(ctx, folders[0].root.Path, nil, api.ScanTriggerScanPack, scanbase.FullScanContext{
		SessionID: sessionID, ProjectID: strings.TrimSpace(tctx.Identity.ProjectID), Categories: categories,
	})
	if err != nil {
		return "", err
	}
	if tctx.Effects.Out != nil && pass.ID != "" {
		tctx.Effects.Out.OwnerRef = pass.ID
	}
	if !waits {
		return v.fullPassReceiptFromSnapshot(ctx, pass, options, rejectFmt)
	}
	return v.waitForFullPassReceipt(ctx, pass, options, scanPackWaitDuration(args["timeout_ms"]), rejectFmt)
}

func (v ResultViews) fullPassReceiptFromSnapshot(ctx context.Context, fallback scanbase.FullPass, options ReceiptOptions, rejectFmt *guidance.StaticRejectFormatter) (string, error) {
	if v.FullPasses != nil && fallback.ID != "" {
		snap, err := v.FullPasses.FullPassForReceipt(ctx, fallback.ID)
		if err != nil {
			return "", err
		}
		if snap == nil {
			return "", scanbase.FormatDrilldownReject(&scanbase.DrilldownReject{
				Code: policycode.ScanPassNotFound,
				Data: map[string]any{
					"pass_id": fallback.ID,
				},
			}, rejectFmt)
		}
		options.scanPaths = snap.ScanPaths
		out, err := v.FullPassReceipt(ctx, snap.Pass, options)
		return out, scanbase.MapDrilldownReject(err, rejectFmt)
	}
	out, err := v.FullPassReceipt(ctx, fallback, options)
	return out, scanbase.MapDrilldownReject(err, rejectFmt)
}

func (folder *scanFolder) selectScanners(ctx context.Context, scannerReg scanbase.CodeScannerRegistry, rawCategories any, rejectFmt *guidance.StaticRejectFormatter) ([]api.ScanCategory, string, error) {
	source := api.CodeScan{ScanSource: api.ScanSource{WorkerSource: folder.worker}, CanonicalPath: folder.root.Path}
	selection := scanbase.SelectedScanners(ctx, scannerReg, source.ScanPolicyRoot())
	var unread *scancatalog.UnreadSelectionError
	selected := selection.Scanners(func(cause *scancatalog.UnreadSelectionError) {
		unread = cause
	})
	selectionFault := ""
	if unread != nil {
		selectionFault = unread.Error()
	}
	categories, err := scanbase.ParseScanCategoryArgs(rawCategories)
	if err != nil {
		return nil, "", scanbase.FormatPackReject(&scanbase.PackReject{
			Code: policycode.ScanPackCategoryInvalid,
			Data: map[string]any{
				"detail":           err.Error(),
				"valid_categories": packCategoryHintList(selected),
			},
		}, rejectFmt)
	}
	matching := selection.ForCategories(categories)
	scanners := matching.Scanners(scanbase.LogUnreadSelection(ctx, source.ScanPolicyRoot()))
	if len(scanners) == 0 {
		ids := ScannerIDs(selected)
		return nil, "", scanbase.FormatPackReject(&scanbase.PackReject{
			Code: policycode.ScanPackNoHostEngine,
			Data: map[string]any{
				"categories":           categoryStrings(categories),
				"project_dir":          scanRootDisplay(folder.root),
				"engines":              strings.Join(ids, ", "),
				"scan_no_engines":      len(ids) == 0 && unread == nil,
				"scan_selection_fault": selectionFault,
				"valid_categories":     packCategoryHintList(selected),
			},
		}, rejectFmt)
	}
	folder.scanners = scanners
	return categories, selectionFault, nil
}

func scanRootDisplay(root projectroot.RootRef) string {
	if root.Label == "" {
		return "."
	}
	return "@" + root.Label
}

func (v ResultViews) waitForFullPassReceipt(ctx context.Context, pass scanbase.FullPass, options ReceiptOptions, timeout time.Duration, rejectFmt *guidance.StaticRejectFormatter) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	latest, waitErr := v.waitForFullPass(waitCtx, pass.ID)
	cancel()
	if waitErr == nil {
		return v.fullPassReceiptFromSnapshot(ctx, latest, options, rejectFmt)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(waitErr, context.DeadlineExceeded) || errors.Is(waitErr, context.Canceled) {
		if latest.ID == "" {
			latest = pass
		}
		options.waitTimedOut = true
		return v.fullPassReceiptFromSnapshot(ctx, latest, options, rejectFmt)
	}
	return "", waitErr
}

func (v ResultViews) waitForScanPackReceipt(ctx context.Context, ids []string, options ReceiptOptions, timeout time.Duration) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	completedIDs, waitErr := v.waitForScanPack(waitCtx, ids)
	cancel()
	if len(completedIDs) > 0 {
		ids = completedIDs
	}
	if waitErr == nil {
		return v.scanPackReceipt(ctx, ids, options)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(waitErr, context.DeadlineExceeded) || errors.Is(waitErr, context.Canceled) {
		options.waitTimedOut = true
		return v.scanPackReceipt(ctx, ids, options)
	}
	return "", waitErr
}

func scanPackWaitDuration(raw any) time.Duration {
	milliseconds := int64(defaultScanPackWait / time.Millisecond)
	switch value := raw.(type) {
	case int:
		milliseconds = int64(value)
	case int64:
		milliseconds = value
	case float64:
		milliseconds = int64(value)
	}
	if milliseconds <= 0 {
		return defaultScanPackWait
	}
	duration := time.Duration(milliseconds) * time.Millisecond
	if duration > maxScanPackWait {
		return maxScanPackWait
	}
	return duration
}
