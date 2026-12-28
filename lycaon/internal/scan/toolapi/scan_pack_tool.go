package toolapi

import (
	"context"
	"errors"
	"fmt"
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
	categories, err := scanbase.ParseScanCategoryArgs(args["categories"])
	if err != nil {
		return "", scanbase.FormatPackReject(&scanbase.PackReject{
			Code: policycode.ScanPackCategoryInvalid,
			Data: map[string]any{
				"detail":           err.Error(),
				"valid_categories": packCategoryHintList(scannerReg),
			},
		}, rejectFmt)
	}
	var matched []scanbase.ScannerMeta
	if lister, ok := scannerReg.(interface {
		ListVisible(categories ...api.ScanCategory) ([]scanbase.ScannerMeta, error)
	}); ok {
		matched, err = lister.ListVisible(categories...)
		if err != nil {
			return "", fmt.Errorf("load scanner inventory: %w", err)
		}
	} else {
		matched = scannerReg.List(categories...)
	}
	if len(matched) == 0 {
		if lister, ok := scannerReg.(interface {
			ListVisible(categories ...api.ScanCategory) ([]scanbase.ScannerMeta, error)
		}); ok {
			if _, err := lister.ListVisible(); err != nil {
				return "", fmt.Errorf("load scanner inventory: %w", err)
			}
		}
		ids := RegistryScannerIDs(scannerReg)
		return "", scanbase.FormatPackReject(&scanbase.PackReject{
			Code: policycode.ScanPackNoHostEngine,
			Data: map[string]any{
				"categories":       categoryStrings(categories),
				"project_dir":      scanRootDisplay(tctx),
				"engines":          strings.Join(ids, ", "),
				"scan_no_engines":  len(ids) == 0,
				"valid_categories": packCategoryHintList(scannerReg),
			},
		}, rejectFmt)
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
			return v.scanPackReceipt(ctx, ids, ReceiptOptions{scope: scope})
		}
		return v.waitForScanPackReceipt(ctx, ids, scanPackWaitDuration(args["timeout_ms"]), scope)
	}
	pass, err := requestScanPackPass(ctx, scannerReg, full, projectDir, categories,
		scanbase.FullScanContext{SessionID: sessionID, ProjectID: strings.TrimSpace(tctx.Identity.ProjectID)})
	if err != nil {
		return "", err
	}
	if tctx.Effects.Out != nil {
		tctx.Effects.Out.OwnerRef = pass.ID
	}
	if !waits {
		return v.fullPassReceiptFromSnapshot(ctx, pass, ReceiptOptions{scope: scope}, rejectFmt)
	}
	return v.waitForFullPassReceipt(ctx, pass, scanPackWaitDuration(args["timeout_ms"]), scope, rejectFmt)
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
					"pass_id":                         fallback.ID,
					"pass_unavailable_before_receipt": true,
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

func (v ResultViews) waitForFullPassReceipt(ctx context.Context, pass scanbase.FullPass, timeout time.Duration, scope CallerScope, rejectFmt *guidance.StaticRejectFormatter) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	latest, waitErr := v.waitForFullPass(waitCtx, pass.ID)
	cancel()
	if waitErr == nil {
		return v.fullPassReceiptFromSnapshot(ctx, latest, ReceiptOptions{scope: scope}, rejectFmt)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(waitErr, context.DeadlineExceeded) || errors.Is(waitErr, context.Canceled) {
		if latest.ID == "" {
			latest = pass
		}
		return v.fullPassReceiptFromSnapshot(ctx, latest, ReceiptOptions{waitTimedOut: true, scope: scope}, rejectFmt)
	}
	return "", waitErr
}

func (v ResultViews) waitForScanPackReceipt(ctx context.Context, ids []string, timeout time.Duration, scope CallerScope) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	completedIDs, waitErr := v.waitForScanPack(waitCtx, ids)
	cancel()
	if len(completedIDs) > 0 {
		ids = completedIDs
	}
	if waitErr == nil {
		return v.scanPackReceipt(ctx, ids, ReceiptOptions{scope: scope})
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(waitErr, context.DeadlineExceeded) || errors.Is(waitErr, context.Canceled) {
		return v.scanPackReceipt(ctx, ids, ReceiptOptions{waitTimedOut: true, scope: scope})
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
	scanners := scanbase.ListSelectedScanners(ctx, scannerReg, projectDir, categories...)
	if len(scanners) == 0 {
		return scanbase.FullPass{}, fmt.Errorf("%w %v", scancatalog.ErrNoScannerForCategories, categories)
	}
	scannerIDs := make([]string, 0, len(scanners))
	for _, meta := range scanners {
		scannerIDs = append(scannerIDs, meta.ID)
	}
	return full.RequestFull(ctx, projectDir, scannerIDs, api.ScanTriggerScanPack, bind)
}
