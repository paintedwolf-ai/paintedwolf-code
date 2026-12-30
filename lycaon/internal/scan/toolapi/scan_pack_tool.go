package toolapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	// Root resolution owns the structured no-root rejection.
	projectDir, err := resolveScanRoot(ctx, tctx)
	if err != nil {
		return "", err
	}
	selectionFault := ""
	var selected []scanbase.ScannerMeta
	var matchedAny bool
	if _, isProjectReg := scannerReg.(scanbase.ProjectScannerRegistry); !isProjectReg {
		if vl, ok := scannerReg.(interface {
			ListVisible(...api.ScanCategory) ([]scanbase.ScannerMeta, error)
		}); ok {
			visible, listErr := vl.ListVisible()
			if listErr != nil {
				return "", fmt.Errorf("load scanner inventory: %w", listErr)
			}
			selected = visible
			categories, err := scanbase.ParseScanCategoryArgs(args["categories"])
			if err != nil {
				return "", scanbase.FormatPackReject(&scanbase.PackReject{
					Code: policycode.ScanPackCategoryInvalid,
					Data: map[string]any{
						"detail":           err.Error(),
						"valid_categories": packCategoryHintList(selected),
					},
				}, rejectFmt)
			}
			for _, meta := range selected {
				if len(categories) == 0 {
					matchedAny = true
					break
				}
				for _, want := range categories {
					if slices.Contains(meta.Categories, want) {
						matchedAny = true
						break
					}
				}
				if matchedAny {
					break
				}
			}
			if !matchedAny {
				return "", scanbase.FormatPackReject(&scanbase.PackReject{
					Code: policycode.ScanPackNoHostEngine,
					Data: map[string]any{
						"categories":           categoryStrings(categories),
						"project_dir":          scanRootDisplay(tctx),
						"engines":              strings.Join(ScannerIDs(selected), ", "),
						"scan_no_engines":      len(ScannerIDs(selected)) == 0,
						"scan_selection_fault": selectionFault,
						"valid_categories":     packCategoryHintList(selected),
					},
				}, rejectFmt)
			}
		}
	}
	if !matchedAny {
		selected = scanbase.SelectedScanners(ctx, scannerReg, projectDir).Scanners(func(cause *scancatalog.UnreadSelectionError) {
			selectionFault = cause.Error()
		})
	}
	categories, err := scanbase.ParseScanCategoryArgs(args["categories"])
	if err != nil {
		return "", scanbase.FormatPackReject(&scanbase.PackReject{
			Code: policycode.ScanPackCategoryInvalid,
			Data: map[string]any{
				"detail":           err.Error(),
				"valid_categories": packCategoryHintList(selected),
			},
		}, rejectFmt)
	}
	if !matchedAny {
		if _, err := scanbase.RequireSelectedScanners(ctx, scannerReg, projectDir, categories...); err != nil {
			return "", scanbase.FormatPackReject(&scanbase.PackReject{
				Code: policycode.ScanPackNoHostEngine,
				Data: map[string]any{
					"categories":           categoryStrings(categories),
					"project_dir":          scanRootDisplay(tctx),
					"engines":              strings.Join(ScannerIDs(selected), ", "),
					"scan_no_engines":      len(ScannerIDs(selected)) == 0,
					"scan_selection_fault": selectionFault,
					"valid_categories":     packCategoryHintList(selected),
				},
			}, rejectFmt)
		}
	}
	paths, err := resolveScanPaths(ctx, args["paths"], tctx)
	if err != nil {
		return "", err
	}
	scope, err := v.resolveCallerScope(ctx, tctx)
	if err != nil {
		return "", err
	}
	completion, _ := args["completion"].(string)
	waits := strings.TrimSpace(completion) == "summary"
	options := ReceiptOptions{scope: scope, selectionFault: selectionFault}
	sessionID := strings.TrimSpace(tctx.Identity.SessionID)
	if len(paths) > 0 {
		ids, err := enqueuePathScanPack(ctx, coord, scannerReg, projectDir, categories, paths, sessionID)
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
	pass, err := requestScanPackPass(ctx, scannerReg, full, projectDir, categories,
		scanbase.FullScanContext{SessionID: sessionID, ProjectID: strings.TrimSpace(tctx.Identity.ProjectID)})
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

// scanRootDisplay renders the scan root the way the model addresses the
// folder it resolved from: an @label token for the session folder, never the
// host path.
func scanRootDisplay(tctx tools.ToolContext) string {
	active, err := projectroot.ActiveRoot(tctx.Source.Roots, tctx.Source.ActiveRootID)
	if err != nil || active.Label == "" {
		return "."
	}
	return "@" + active.Label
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

// enqueuePathScanPack creates ad hoc scans of explicit paths.
func enqueuePathScanPack(ctx context.Context, coord scanbase.ScanCoordinator, scannerReg scanbase.CodeScannerRegistry, projectDir string, categories []api.ScanCategory, paths []string, sessionID string) ([]string, error) {
	records, err := scanbase.EnqueueMatchingScanners(ctx, coord, scannerReg, scanbase.EnqueueRequest{
		ProjectDir: projectDir, Categories: categories, Paths: paths,
		SessionID: sessionID, Trigger: api.ScanTriggerScanPack,
	})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	return ids, nil
}

// requestScanPackPass asks the cadence for a full pass by every selected scanner of the categories.
func requestScanPackPass(ctx context.Context, scannerReg scanbase.CodeScannerRegistry, full scanbase.FullScanRequester, projectDir string, categories []api.ScanCategory, bind scanbase.FullScanContext) (scanbase.FullPass, error) {
	selection, err := scanbase.RequireSelectedScanners(ctx, scannerReg, projectDir, categories...)
	if err != nil {
		return scanbase.FullPass{}, err
	}
	scanners := selection.Scanners(scanbase.LogUnreadSelection(ctx, projectDir))
	scannerIDs := make([]string, 0, len(scanners))
	for _, meta := range scanners {
		scannerIDs = append(scannerIDs, meta.ID)
	}
	return full.RequestFull(ctx, projectDir, scannerIDs, api.ScanTriggerScanPack, bind)
}
