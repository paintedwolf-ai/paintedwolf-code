package hostfacts

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/releasecontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestReaderCompatibilityUsesEveryStockTemplateRoot(t *testing.T) {
	stock, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "load stock catalog", err)
	const fact = oarcopy.HostFactNamespace + ".consumer_probe"
	const expression = "{{ " + fact + " }}"
	decl := &oar.EngineDeclaration{HostFacts: []oar.HostFactDecl{
		{Name: fact, Diagnostic: true, CompatibilityOnly: true},
	}}
	check := func(idx prompts.ReaderFactConsumerIndex) error {
		return releasecontract.CheckCompatibilityOnlyConsumers(decl, oar.ShippedConsumerIndex{}, idx)
	}
	control := *stock
	control.Loaded = maps.Clone(stock.Loaded)
	population := map[string][]string{}
	for _, root := range extpacks.UnitKindRoots() {
		if extpacks.IsReaderTemplateUnit(root) {
			population[root] = nil
		}
	}
	if len(population) == 0 {
		t.Fatal("no Reader roots")
	}
	var headers, excluded int
	for _, id := range stock.LoadedUnitIDs() {
		unit := stock.Loaded[id]
		root := extpacks.KindRootForUnitID(id)
		if _, declared := population[root]; !declared || !stock.StockAuthority(unit.WinnerPackID) {
			continue
		}
		path, ok := stock.UnitPath(id)
		if !ok {
			t.Fatalf("missing source for %s", id)
		}
		if filepath.Ext(path.String()) != ".md" || strings.HasPrefix(id, extpacks.GateFeedbackUnitIDPrefix) {
			unit.Content = []byte(expression)
			control.Loaded[id] = unit
			excluded++
			continue
		}
		population[root] = append(population[root], id)
		if strings.HasPrefix(id, promptunit.UnitIDPrefix) {
			unit.Content = []byte("---\ndescription: '" + expression + "'\n---\nbody")
			control.Loaded[id] = unit
			headers++
		}
	}
	if headers == 0 || excluded == 0 {
		t.Fatalf("empty controls: %d headers and %d non-templates", headers, excluded)
	}
	idx, err := prompts.IndexReaderFactConsumers(&control)
	contractcheck.FailErr(t, "index controls", err)
	contractcheck.FailErr(t, "metadata cannot consume facts", check(idx))
	for root, ids := range population {
		t.Run(root, func(t *testing.T) {
			if len(ids) == 0 {
				t.Fatal("no stock templates")
			}
			missing := *stock
			missing.Loaded = maps.Clone(stock.Loaded)
			orphan := missing.Loaded[ids[0]]
			orphan.Contributions = nil
			missing.Loaded[ids[0]] = orphan
			if _, err := prompts.IndexReaderFactConsumers(&missing); err == nil {
				t.Fatal("accepted missing winner source")
			}
			mutated := *stock
			mutated.Loaded = maps.Clone(stock.Loaded)
			for _, id := range ids {
				unit := mutated.Loaded[id]
				unit.Content = []byte(expression)
				mutated.Loaded[id] = unit
			}
			idx, err := prompts.IndexReaderFactConsumers(&mutated)
			contractcheck.FailErr(t, "index stock templates", err)
			if got := idx.RawConsumersFor(fact); !slices.Equal(got, ids) {
				t.Fatalf("consumers %v, want %v", got, ids)
			}
			if check(idx) == nil {
				t.Fatal("compatibility-only consumption accepted")
			}
		})
	}
}
