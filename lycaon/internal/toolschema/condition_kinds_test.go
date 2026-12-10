package toolschema_test

import (
	"encoding/json"
	"os"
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
		testutil.FailErr(t, "unmarshal YAML document", err)
	}
	decls := doc["x-paintedwolf-condition-kinds"].(map[string]any)
	decl, _ := decls[kind].(map[string]any)
	if decl == nil {
		decl = map[string]any{}
	}
	edit(decl)
	decls[kind] = decl
	out, err := yaml.Marshal(doc)
	testutil.FailErr(t, "yaml.Marshal failed", err)
	return out
}

func TestConditionKindDeclarationsRefuseIncoherentEntries(t *testing.T) {
	for name, data := range conditionKindUnits(t) {
		entry, err := toolschema.ParseEntry(name, data)
		if err != nil {
			t.Fatalf("shipped %s: %v", name, err)
		}
		arguments := toolschema.ConditionArguments(entry.Schema)
		for kind, decl := range entry.ConditionKinds {
			refusals := map[string]func(map[string]any){
				"unknown property":     func(d map[string]any) { d["undeclared_property"] = true },
				"undeclared argument":  func(d map[string]any) { d["arguments"] = append(asStrings(d["arguments"]), "undeclared_argument") },
				"kind as an argument":  func(d map[string]any) { d["arguments"] = append(asStrings(d["arguments"]), "kind") },
				"one_shot and _with":   func(d map[string]any) { d["one_shot"] = true; d["one_shot_with"] = "x" },
				"one_shot_with absent": func(d map[string]any) { d["one_shot_with"] = "undeclared_argument" },
			}
			if !arguments["root"] || !contains(decl.Arguments, "root") {
				refusals["source_backed without root"] = func(d map[string]any) { d["source_backed"] = true }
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

// The condition-kind declarations sit beside the schema, so the projection the
// model receives for wait and watch keeps the bytes recorded before they were
// added.
func TestConditionKindDeclarationsLeaveTheProjectedSchemasUnchanged(t *testing.T) {
	golden, err := os.ReadFile("testdata/wait_watch_projection.golden.json")
	testutil.FailErr(t, "read file", err)
	out := map[string]any{}
	for name, data := range conditionKindUnits(t) {
		entry, err := toolschema.ParseEntry(name, data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out[name] = toolschema.ProjectArgsSchema(entry.Schema)
	}
	got, err := json.MarshalIndent(out, "", "  ")
	testutil.FailErr(t, "json.MarshalIndent failed", err)
	if string(got)+"\n" != string(golden) {
		t.Fatalf("projected wait/watch schemas changed:\n%s", got)
	}
}
