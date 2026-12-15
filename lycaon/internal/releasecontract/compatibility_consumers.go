package releasecontract

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/prompts"
)

// CheckBundledCompatibilityOnlyConsumers verifies that no compatibility-only
// host fact in the bundled engine declaration has any live consumer in the
// compiled stock OAR consumer index or stock Reader consumer index.
func CheckBundledCompatibilityOnlyConsumers(ctx context.Context) error {
	if err := anchorcatalog.InstallBundled(); err != nil {
		return fmt.Errorf("install bundled anchor catalog: %w", err)
	}
	if err := oar.InstallEngineDeclarationBundled(""); err != nil {
		return err
	}
	eff, err := extpacks.ResolveStockCatalog(ctx, nil)
	if err != nil {
		return fmt.Errorf("resolve stock catalog: %w", err)
	}
	decl := oar.InstalledEngineDeclaration()
	oarIdx, err := oar.IndexEffectiveConsumers(eff, "", decl)
	if err != nil {
		return fmt.Errorf("index stock OAR consumers: %w", err)
	}
	readerIdx, err := prompts.IndexReaderFactConsumers(eff)
	if err != nil {
		return fmt.Errorf("index stock Reader consumers: %w", err)
	}
	return CheckCompatibilityOnlyConsumers(decl, oarIdx, readerIdx)
}

// CheckCompatibilityOnlyConsumers enforces that no fact declared with
// compatibility_only: true is consumed in the compiled OAR index or the
// compiled Reader index. Qualified host-fact references in templates are
// always rejected; bare names are rejected only when they are declared Reader
// scalar aliases rather than unrelated same-spelled template variables.
func CheckCompatibilityOnlyConsumers(
	decl *oar.EngineDeclaration,
	oarIdx oar.ShippedConsumerIndex,
	readerIdx prompts.ReaderFactConsumerIndex,
) error {
	if decl == nil {
		return fmt.Errorf("compatibility-only consumer check: nil engine declaration")
	}
	for _, f := range decl.HostFacts {
		if !f.CompatibilityOnly {
			continue
		}
		if !f.Diagnostic || f.ReviewDetail != "" || f.ToolProperty != "" {
			return fmt.Errorf("host fact %s marks compatibility_only without diagnostic-only classification", f.Name)
		}
		if consumers := oarIdx.ConsumersForFact(f.Name); len(consumers) > 0 {
			return fmt.Errorf("compatibility-only host fact %s is consumed by stock OAR surface %s", f.Name, consumers[0].String())
		}
		if fnConsumers := oarIdx.ConsumersForFunction(f.Name); len(fnConsumers) > 0 {
			return fmt.Errorf("compatibility-only host fact %s is consumed as stock OAR function by %s", f.Name, fnConsumers[0].String())
		}
		if units := readerIdx.RawConsumersFor(f.Name); len(units) > 0 {
			return fmt.Errorf("compatibility-only host fact %s is consumed by stock Reader template %s", f.Name, units[0])
		}
		bare := strings.TrimPrefix(f.Name, oarcopy.HostFactNamespace+".")
		if bare != "" && bare != f.Name && readerIdx.HasDeclaredScalar(bare) {
			if units := readerIdx.ConsumersForScalar(bare); len(units) > 0 {
				return fmt.Errorf("compatibility-only host fact %s is consumed via declared Reader alias %s in %s", f.Name, bare, units[0])
			}
		}
	}
	return nil
}
