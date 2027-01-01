package catalogview

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolrejection"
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

// A refused row is named by the part its author wrote wrongly, with the measure
// and the bound, and by no other column.
func TestARefusedRowNamesWhatItsAuthorWrote(t *testing.T) {
	view, err := Build(t.Context(), configlayout.FindModuleRoot(), extpackstest.StockCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	brief := map[string]any{"goal": "Read", "done_when": []any{"Read"}}
	paths := make([]any, 13)
	for i := range paths {
		paths[i] = "notes.txt"
	}
	for field, tc := range map[string]struct {
		row    map[string]any
		states []string
	}{
		"scope.paths":     {map[string]any{"agent_type": "reader", "brief": brief, "scope": map[string]any{"mode": "read", "paths": paths}}, []string{"13", "12"}},
		"scope.mode":      {map[string]any{"agent_type": "reader", "brief": brief, "scope": map[string]any{"mode": "look"}}, []string{"read", "write"}},
		"name":            {map[string]any{"agent_type": "reader", "brief": brief, "name": strings.Repeat("n", 65)}, []string{"65", "64"}},
		"brief":           {map[string]any{"agent_type": "reader", "brief": map[string]any{"goal": "Read"}}, []string{"done_when"}},
		"brief.done_when": {map[string]any{"agent_type": "reader", "brief": map[string]any{"goal": "Read", "done_when": []any{}}}, []string{"0", "1"}},
		"files[1]":        {map[string]any{"agent_type": "reader", "brief": brief, "files": []any{"a", 2}}, []string{"string"}},
	} {
		reject := toolrejection.AsToolReject(view.ValidateRow(WorkerShape, tc.row))
		if reject == nil || reject.Data["field"] != field {
			t.Errorf("%s: refused with %+v", field, reject)
			continue
		}
		reason, _ := reject.Data["reason"].(string)
		for _, want := range tc.states {
			if !strings.Contains(reason, want) {
				t.Errorf("%s: %q does not state %q", field, reason, want)
			}
		}
		if strings.Contains(reason, "agent_type") {
			t.Errorf("%s: %q names a column that is right", field, reason)
		}
	}
}
