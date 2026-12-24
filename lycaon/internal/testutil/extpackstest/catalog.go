// Package extpackstest stages effective catalogs for tests.
package extpackstest

import (
	"context"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
)

var (
	stockCatalogMu  sync.Mutex
	stockCatalogGen uint64
	stockCatalog    *extpacks.EffectiveCatalog
)

// StockCatalog resolves the shipped stock catalog with default desired state,
// once per bundled-source generation.
func StockCatalog(t *testing.T) *extpacks.EffectiveCatalog {
	t.Helper()
	gen := config.SourceGeneration()
	stockCatalogMu.Lock()
	defer stockCatalogMu.Unlock()
	if stockCatalog != nil && stockCatalogGen == gen {
		return stockCatalog
	}
	catalog, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "resolve stock catalog", err)
	stockCatalog = catalog
	stockCatalogGen = gen
	return stockCatalog
}

func Resolve(ctx context.Context, desired extpacks.DesiredState, scanners extpacks.ScannerRequirementChecker) (*extpacks.EffectiveCatalog, error) {
	content, err := extpacks.DiscoverAllContent(ctx, nil)
	if err != nil {
		return nil, err
	}
	return extpacks.Resolve(ctx, extpacks.ResolveInput{
		Packs:    content,
		Desired:  desired,
		Scanners: scanners,
	}), nil
}

func Disabled(packID string) extpacks.DesiredState {
	enabled := false
	return extpacks.DesiredState{
		Format: extpacks.DesiredFormat,
		Packs:  []extpacks.DesiredPack{{ID: packID, Enabled: &enabled}},
		Own:    map[string]string{},
	}
}

// WithUnit returns a catalog that loads base's units and body as unit id.
func WithUnit(base *extpacks.EffectiveCatalog, id, body string) *extpacks.EffectiveCatalog {
	loaded := map[string]extpacks.UnitEffective{}
	maps.Copy(loaded, base.Loaded)
	loaded[id] = extpacks.UnitEffective{
		ID: id, Kind: extpacks.KindRootForUnitID(id), WinnerPackID: "fixture/unit",
		Content: []byte(body), Status: extpacks.UnitStatusLoaded,
	}
	return &extpacks.EffectiveCatalog{Loaded: loaded}
}

// AddMarkdown adds a loaded template with a corresponding winning contribution.
func AddMarkdown(c *extpacks.EffectiveCatalog, pack, id, body string) {
	content := []byte(body)
	c.Loaded[id] = extpacks.UnitEffective{
		ID: id, Kind: extpacks.KindRootForUnitID(id), WinnerPackID: pack,
		Content: content, Status: extpacks.UnitStatusLoaded,
		Contributions: []extpacks.UnitContribution{{
			PackID: pack, Path: extpacks.OnDisk(strings.TrimSuffix(id, ".md") + ".md"), Content: content,
		}},
	}
}
