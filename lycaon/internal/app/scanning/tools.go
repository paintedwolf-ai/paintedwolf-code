package scanning

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/guidance"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools"
)

// RegisterTools registers scan tools in the executor registry.
func (r *Runtime) RegisterTools(
	reg *tools.DefaultRegistry,
	rejections *guidance.StaticRejectFormatter,
	settingsSvc *settings.Service,
	accounting scantoolapi.InventoryAccounting,
	resolveScope func(context.Context, tools.ToolContext) (scantoolapi.CallerScope, error),
) error {
	var scannerSettings *settings.SecurityScannersStore
	if settingsSvc != nil {
		scannerSettings = settingsSvc.SecurityScanners
	}
	views := scantoolapi.ResultViews{
		Reads:        r.Store.Reads,
		FullPasses:   r.Store.FullPasses,
		ResolveScope: resolveScope,
	}
	if err := scantoolapi.RegisterScanTools(reg, r.Coordinator, views, r.Registry, r.Cadence, rejections, scannerSettings, accounting); err != nil {
		return fmt.Errorf("scan tools: %w", err)
	}
	return nil
}
