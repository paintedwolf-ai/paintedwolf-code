package toolschema_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
	"gopkg.in/yaml.v3"
)

// conditionKindUnits returns the shipped wait and watch unit bodies.
func conditionKindUnits(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, name := range []string{"wait", "watch"} {
		data, err := config.Read(config.ToolSchemasDir.Join(name + ".yaml"))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		out[name] = data
	}
	return out
}

// mutateDeclaration rewrites one kind's declaration in a unit body.
func mutateDeclaration(t *testing.T, data []byte, kind string, edit func(map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("unmarshal condition-kind schema: %v", err)
	}
	decls, _ := doc["x-paintedwolf-condition-kinds"].(map[string]any)
	if decls == nil {
		decls = map[string]any{}
		doc["x-paintedwolf-condition-kinds"] = decls
	}
	decl, _ := decls[kind].(map[string]any)
	if decl == nil {
		decl = map[string]any{}
	}
	edit(decl)
	decls[kind] = decl
	out, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal condition-kind schema: %v", err)
	}
	return out
}

func TestConditionPropertiesStayOutsideModelArguments(t *testing.T) {
	for name, data := range conditionKindUnits(t) {
		var doc map[string]any
		if err := yaml.Unmarshal(data, &doc); err != nil {
			testutil.FailErr(t, "unmarshal YAML document", err)
		}
		with, err := toolschema.ParseEntry(name, data)
		if err != nil || len(with.ConditionKinds) == 0 {
			t.Fatalf("%s: expected declared condition properties, got %v", name, err)
		}
		delete(doc, "x-paintedwolf-condition-kinds")
		stripped, err := yaml.Marshal(doc)
		testutil.FailErr(t, "yaml.Marshal failed", err)
		without, err := toolschema.ParseEntry(name, stripped)
		testutil.FailErr(t, "toolschema.ParseEntry failed", err)
		if !reflect.DeepEqual(toolschema.ProjectArgsSchema(with.Schema), toolschema.ProjectArgsSchema(without.Schema)) {
			t.Errorf("%s: host condition properties changed the model's argument contract", name)
		}
	}
}

func TestConditionKindDeclarationsRefuseIncoherentEntries(t *testing.T) {
	pairs := 0
	for name, data := range conditionKindUnits(t) {
		entry, err := toolschema.ParseEntry(name, data)
		if err != nil {
			t.Fatalf("shipped %s: %v", name, err)
		}
		arguments := toolschema.ConditionArguments(entry.Schema)
		for kind, decl := range entry.ConditionKinds {
			refusals := map[string]func(map[string]any){
				"unknown property":                             func(d map[string]any) { d["undeclared_property"] = true },
				"undeclared argument":                          func(d map[string]any) { d["arguments"] = append(asStrings(d["arguments"]), "undeclared_argument") },
				"kind as an argument":                          func(d map[string]any) { d["arguments"] = append(asStrings(d["arguments"]), "kind") },
				"one_shot_with absent":                         func(d map[string]any) { d["one_shot_with"] = "undeclared_argument" },
				"scheduled without standing":                   func(d map[string]any) { d["scheduled"] = true; d["standing"] = false },
				"worker_decision without coordinator_snapshot": func(d map[string]any) { d["worker_decision"] = true; d["coordinator_snapshot"] = false },
			}
			if !arguments["root"] || !contains(decl.Arguments, "root") {
				refusals["source_backed without root"] = func(d map[string]any) { d["source_backed"] = true }
			}
			if len(decl.Arguments) != 0 {
				// one_shot_with naming a declared argument is coherent until one_shot joins it.
				with := func(d map[string]any) { delete(d, "one_shot"); d["one_shot_with"] = decl.Arguments[0] }
				if _, err := toolschema.ParseEntry(name, mutateDeclaration(t, data, kind, with)); err != nil {
					t.Errorf("%s/%s: one_shot_with a declared argument was refused: %v", name, kind, err)
				}
				both := func(d map[string]any) { with(d); d["one_shot"] = true }
				if _, err := toolschema.ParseEntry(name, mutateDeclaration(t, data, kind, both)); err == nil || !strings.Contains(err.Error(), "declares both one_shot and one_shot_with") {
					t.Errorf("%s/%s: one_shot beside one_shot_with = %v, want refusal of the pair", name, kind, err)
				}
				pairs++
			}
			for label, edit := range refusals {
				if _, err := toolschema.ParseEntry(name, mutateDeclaration(t, data, kind, edit)); err == nil {
					t.Errorf("%s/%s: %s was accepted", name, kind, label)
				}
			}
		}
		unenumerated := mutateDeclaration(t, data, "undeclared_kind", func(map[string]any) {})
		if _, err := toolschema.ParseEntry(name, unenumerated); err == nil || !strings.Contains(err.Error(), "undeclared_kind") {
			t.Errorf("%s: a kind outside the enum was accepted (err %v)", name, err)
		}
	}
	if pairs == 0 {
		t.Fatal("no shipped kind declares an argument to pair with one_shot")
	}
}

func TestConditionKindEnumRejectsNonStringValues(t *testing.T) {
	for name, data := range conditionKindUnits(t) {
		var doc map[string]any
		testutil.FailErr(t, "unmarshal "+name, yaml.Unmarshal(data, &doc))
		schema := doc["schema"].(map[string]any)
		props := schema["properties"].(map[string]any)
		conds := props["conditions"].(map[string]any)
		items := conds["items"].(map[string]any)
		itemProps := items["properties"].(map[string]any)
		kind := itemProps["kind"].(map[string]any)
		kind["enum"] = append(kind["enum"].([]any), 42)
		mutated, err := yaml.Marshal(doc)
		testutil.FailErr(t, "marshal "+name, err)
		if _, err := toolschema.ParseEntry(name, mutated); err == nil {
			t.Errorf("%s: non-string value in conditions kind enum was accepted", name)
		}
	}
}

func asStrings(v any) []any {
	items, _ := v.([]any)
	return append([]any(nil), items...)
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
