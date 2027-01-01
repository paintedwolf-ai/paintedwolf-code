package catalogview

import (
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

func TestTheInstalledViewHasTheShapeOfEveryRowItChecks(t *testing.T) {
	view, err := Build(t.Context(), configlayout.FindModuleRoot(), extpackstest.StockCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, copied := range []*View{view, view.WithRules(nil), view.WithToolProfiles(nil)} {
		for _, shape := range rowShapes {
			if _, err := shape.in(copied.OperationSchemas); err != nil {
				t.Error(err)
			}
			if _, callable := copied.ToolSchemas.ToolMeta(shape.schema()); callable {
				t.Errorf("the model can call %s", shape.schema())
			}
		}
	}
}

func TestACatalogWithoutARowShapeDoesNotLoad(t *testing.T) {
	for _, shape := range rowShapes {
		eff := extpackstest.StockCatalog(t)
		partial := *eff
		partial.Loaded = make(map[string]extpacks.UnitEffective, len(eff.Loaded))
		for id, unit := range eff.Loaded {
			if id != "tools/operation-schemas/"+shape.schema() {
				partial.Loaded[id] = unit
			}
		}
		if _, err := loadOperationSchemas(&partial); err == nil {
			t.Errorf("a catalog without %s loaded", shape.schema())
		}
	}
}
