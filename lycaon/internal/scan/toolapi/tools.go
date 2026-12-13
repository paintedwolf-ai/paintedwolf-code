package toolapi

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func securityScannersOff(secStore *settings.SecurityScannersStore) bool {
	return secStore != nil && !secStore.Effective().Enabled
}

func securityDisabledReject(rejectFmt *guidance.StaticRejectFormatter) error {
	return scanbase.FormatPackReject(&scanbase.PackReject{
		Code: "SECURITY_DISABLED",
		Data: map[string]any{
			"detail": settings.SecurityScannersOffDetail(),
		},
	}, rejectFmt)
}

// InventoryAccounting reads accepted workflow accounting for a bound scan set.
type InventoryAccounting interface {
	QueryWorkflowInventory(context.Context, string, map[string]any) (string, error)
}

// RecordViewHandlers holds domain-service handlers for the four CT10 recall
// scan record views independent of standalone legacy tool registrations.
type RecordViewHandlers struct {
	List     tools.ToolHandler
	Summary  tools.ToolHandler
	Findings tools.ToolHandler
	Compare  tools.ToolHandler
}

// NewRecordViewHandlers builds domain-service handlers for scan.list,
// scan.summary, scan.findings, and scan.compare.
func NewRecordViewHandlers(
	coord scanbase.ScanCoordinator,
	results ResultViews,
	rejectFmt *guidance.StaticRejectFormatter,
	secStore *settings.SecurityScannersStore,
	accounting InventoryAccounting,
) RecordViewHandlers {
	return RecordViewHandlers{
		List: func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
			if securityScannersOff(secStore) {
				return "", securityDisabledReject(rejectFmt)
			}
			return runScanList(ctx, args, tctx, coord)
		},
		Summary: func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
			if securityScannersOff(secStore) {
				return "", securityDisabledReject(rejectFmt)
			}
			return results.runScanSummary(ctx, args, tctx, coord, rejectFmt)
		},
		Findings: func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
			if securityScannersOff(secStore) {
				return "", securityDisabledReject(rejectFmt)
			}
			if err := rejectSuppliedProjectDir(args, tctx.ActiveRootPath()); err != nil {
				return "", err
			}
			if view, _ := args["view"].(string); view == "accounting" {
				if accounting == nil {
					return "", fmt.Errorf("workflow inventory accounting unavailable")
				}
				return accounting.QueryWorkflowInventory(ctx, tctx.Identity.SessionID, args)
			}
			return results.runScanQuery(ctx, args, tctx, coord, rejectFmt)
		},
		Compare: func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
			if securityScannersOff(secStore) {
				return "", securityDisabledReject(rejectFmt)
			}
			return runScanCompare(ctx, args, tctx, coord, rejectFmt)
		},
	}
}

// RegisterScanTools registers scan_pack and drill-down tools.
func RegisterScanTools(reg *tools.DefaultRegistry, coord scanbase.ScanCoordinator, results ResultViews, scannerReg scanbase.CodeScannerRegistry, full scanbase.FullScanRequester, rejectFmt *guidance.StaticRejectFormatter, secStore *settings.SecurityScannersStore, accounting InventoryAccounting) error {
	if reg == nil || coord == nil || scannerReg == nil || full == nil {
		return fmt.Errorf("registry, coordinator, scan registry, and full scan requester required")
	}
	if err := reg.Register("scan_pack", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		return results.runScanPack(ctx, args, tctx, coord, scannerReg, full, rejectFmt, secStore)
	}); err != nil {
		return err
	}
	handlers := NewRecordViewHandlers(coord, results, rejectFmt, secStore, accounting)
	if err := reg.Register(toolScanList, handlers.List); err != nil {
		return err
	}
	if err := reg.Register(toolScanSummary, handlers.Summary); err != nil {
		return err
	}
	if err := reg.Register(toolScanQuery, handlers.Findings); err != nil {
		return err
	}
	if err := reg.Register(toolScanCompare, handlers.Compare); err != nil {
		return err
	}
	return nil
}

func packCategoryHintList(reg scanbase.CodeScannerRegistry) string {
	cats := RegistryPackCategories(reg)
	cats = append(cats, scanbase.CategoryAll)
	sort.Strings(cats)
	return strings.Join(cats, ", ")
}

func categoryStrings(cats []api.ScanCategory) string {
	parts := make([]string, len(cats))
	for i, c := range cats {
		parts[i] = string(c)
	}
	return strings.Join(parts, ", ")
}
