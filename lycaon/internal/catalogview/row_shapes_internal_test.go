package catalogview

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/tools/argdiag"
	"github.com/lycaon/lycaon/pkg/api"
)

func stockView(t *testing.T) *View {
	t.Helper()
	view, err := Build(t.Context(), configlayout.FindModuleRoot(), extpackstest.StockCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func TestTheInstalledViewHasTheShapeOfEveryRowItChecks(t *testing.T) {
	view := stockView(t)
	for _, copied := range []*View{view, view.WithRules(nil), view.WithToolProfiles(nil)} {
		for _, relation := range shapedRelations() {
			if _, err := copied.rowSchema(relation); err != nil {
				t.Error(err)
			}
			if _, callable := copied.ToolSchemas.ToolMeta(rowSchemaName(relation)); callable {
				t.Errorf("the model can call %s", rowSchemaName(relation))
			}
		}
	}
}

func TestACatalogWithoutARowShapeDoesNotLoad(t *testing.T) {
	for _, relation := range shapedRelations() {
		eff := extpackstest.StockCatalog(t)
		partial := *eff
		partial.Loaded = make(map[string]extpacks.UnitEffective, len(eff.Loaded))
		for id, unit := range eff.Loaded {
			if id != "tools/operation-schemas/"+rowSchemaName(relation) {
				partial.Loaded[id] = unit
			}
		}
		if _, err := loadOperationSchemas(&partial); err == nil {
			t.Errorf("a catalog without %s loaded", rowSchemaName(relation))
		}
	}
}

func insertOf(t *testing.T, relation recordrelations.Name, row map[string]any) recordrelations.WriteRequest {
	t.Helper()
	r := recordrelations.WriteRequest{Relation: relation, Op: recordrelations.RequestInsert, Position: 1, Values: map[string]any{}}
	rel, ok := recordrelations.Lookup(string(relation))
	if !ok {
		t.Fatalf("no relation %s", relation)
	}
	for column, value := range row {
		if text, raw := value.(json.RawMessage); raw {
			value = string(text)
		} else if rel.Write.Columns[column].Shape == recordrelations.ShapeJSON {
			text, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			value = string(text)
		}
		r.Columns = append(r.Columns, column)
		r.Values[column] = value
	}
	return r
}

// samples are texts for the patterns that forms state.
var samples = []string{"a", "refs/heads/main", "2030-01-02T03:04", "03:04", "01890a5d-ac96-774b-bcce-b302099a8057"}

// written builds a value from nothing but a form. whole also writes the members
// that may be left out.
func written(t *testing.T, form argdiag.Form, whole bool) any {
	t.Helper()
	count := 1
	if form.Min != nil && *form.Min > 1 {
		count = int(*form.Min)
	}
	switch {
	case len(form.Either) > 0:
		return written(t, form.Either[0], whole)
	case len(form.Values) > 0:
		return form.Values[0]
	case form.Type == "array":
		if form.Max != nil && *form.Max == 0 {
			return []any{}
		}
		list := make([]any, count)
		for i := range list {
			list[i] = written(t, *form.Items, whole)
		}
		return list
	case form.Type == "object":
		object := map[string]any{}
		for _, m := range form.Members {
			if m.Required || whole {
				object[m.Name] = written(t, m.Form, whole)
			}
		}
		return object
	case form.Type == "integer":
		return count
	case form.Type == "string" && form.Pattern != "":
		i := slices.IndexFunc(samples, regexp.MustCompile(form.Pattern).MatchString)
		if i < 0 {
			t.Fatalf("no sample matches %s", form.Pattern)
		}
		return samples[i]
	case form.Type == "string":
		return strings.Repeat("x", count)
	}
	t.Fatalf("no value is known for the form %+v", form)
	return nil
}

// wrongValues are values that no form of ours takes, each wrong in another way.
var wrongValues = map[string]json.RawMessage{
	"no JSON": json.RawMessage(`not JSON`), "unclosed": json.RawMessage(`[{"a": 1`), "number": json.RawMessage(`7`),
	"text": json.RawMessage(`"x"`), "list of numbers": json.RawMessage(`[[7], 8.5]`), "other members": json.RawMessage(`[{"unheard_of": 1}]`),
}

// One refused value of a JSON column is enough to write one that is accepted: the
// refusal carries the form, and a value made from that form alone passes.
func TestARefusedColumnTellsHowToWriteIt(t *testing.T) {
	view := stockView(t)
	for _, relation := range shapedRelations() {
		rel, _ := recordrelations.Lookup(string(relation))
		for column, spec := range rel.Write.Columns {
			if spec.Authority != recordrelations.ColumnAgent || spec.Shape != recordrelations.ShapeJSON {
				continue
			}
			for name, wrong := range wrongValues {
				found, err := view.CheckRow(insertOf(t, relation, map[string]any{column: wrong}))
				if err != nil {
					t.Fatal(err)
				}
				at := slices.IndexFunc(found.Forms, func(f ColumnForm) bool { return f.Column == column })
				if at < 0 {
					t.Errorf("%s.%s: %s was refused with %+v and no form", relation, column, name, found.Faults)
					continue
				}
				for _, whole := range []bool{false, true} {
					value := written(t, found.Forms[at].Form, whole)
					again, err := view.CheckRow(insertOf(t, relation, map[string]any{column: value}))
					if err != nil {
						t.Fatal(err)
					}
					if slices.ContainsFunc(again.Faults, func(f argdiag.Fault) bool { return f.Column == column }) {
						t.Errorf("%s.%s: %v was written from the form and refused: %+v", relation, column, value, again.Faults)
					}
				}
			}
		}
	}
}

// A refused row can be written right at once: the refusal names every fault and
// gives the form of each column concerned, and of no other.
func TestARefusalNamesEveryFaultOfTheRow(t *testing.T) {
	view := stockView(t)
	for name, tc := range map[string]struct {
		relation recordrelations.Name
		row      map[string]any
		faults   []string
		columns  []string
	}{
		"several columns": {recordrelations.Deliveries, map[string]any{
			"coverage_gaps": []any{"a", map[string]any{"id": "b"}}, "verification": map[string]any{"method": "look"}, "objectives_met": json.RawMessage("done"),
		}, []string{"objectives_met not_json", "coverage_gaps[0] type", "coverage_gaps[1] missing", "verification missing", "verification.method not_allowed", " missing"},
			[]string{"coverage_gaps", "leg_status", "objectives_met", "summary", "verification"}},
		"a column that is no JSON is not missing": {recordrelations.Workers, map[string]any{"brief": json.RawMessage("do it")},
			[]string{"brief not_json"}, []string{"brief"}},
		"one of two columns": {recordrelations.Workers, map[string]any{"agent_type": "reader"}, []string{" one_required"}, []string{"brief", "workflow_work_id"}},
		"the alternative that was meant": {recordrelations.StandingWatches, map[string]any{"conditions": []any{map[string]any{"kind": "git_ref", "root": "app"}}},
			[]string{"conditions[0] missing"}, []string{"conditions"}},
		"no alternative": {recordrelations.StandingWatches, map[string]any{"conditions": []any{map[string]any{"kind": "moon"}}},
			[]string{"conditions[0] no_form"}, []string{"conditions"}},
	} {
		t.Run(name, func(t *testing.T) {
			found, err := view.CheckRow(insertOf(t, tc.relation, tc.row))
			if err != nil {
				t.Fatal(err)
			}
			var faults, columns []string
			for _, fault := range found.Faults {
				faults = append(faults, fault.Field+" "+string(fault.Kind))
			}
			for _, form := range found.Forms {
				columns = append(columns, form.Column)
			}
			for _, list := range [][]string{faults, columns, tc.faults} {
				slices.Sort(list)
			}
			if !slices.Equal(faults, tc.faults) || !slices.Equal(columns, tc.columns) {
				t.Errorf("faults %q columns %q, want %q and %q", faults, columns, tc.faults, tc.columns)
			}
		})
	}
}

// The form of a watch bounds its conditions as the watch service does.
func TestTheFormOfAWatchHasTheBoundsOfItsService(t *testing.T) {
	form, err := stockView(t).ColumnForm(recordrelations.StandingWatches, "conditions")
	if err != nil {
		t.Fatal(err)
	}
	if *form.Min != api.AgentWatchConditionsMinItems || *form.Max != api.AgentWatchConditionsMaxItems {
		t.Errorf("conditions take %d to %d entries", *form.Min, *form.Max)
	}
	for _, one := range form.Items.Either {
		for _, m := range one.Members {
			if m.Name == "every_minutes" && (*m.Form.Min != api.WatchConditionEveryMinutesMin || *m.Form.Max != api.WatchConditionEveryMinutesMax) {
				t.Errorf("every_minutes takes %d to %d", *m.Form.Min, *m.Form.Max)
			}
		}
	}
}
