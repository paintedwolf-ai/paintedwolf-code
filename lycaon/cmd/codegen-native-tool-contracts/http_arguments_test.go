package main

import (
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func shippedHTTPArgumentInputs(t *testing.T) ([]nativemanifest.ToolContractRow, *toolschema.Config, string) {
	t.Helper()
	cfg, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("load native tool manifest: %v", err)
	}
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		t.Fatalf("load bundled schemas: %v", err)
	}
	rows := cfg.ToolContractRows()
	tool, _, err := httpArgumentTable(rows, schemas)
	if err != nil {
		t.Fatalf("shipped HTTP argument table: %v", err)
	}
	return rows, schemas, tool
}

// withEntry returns schemas with tool's entry replaced.
func withEntry(schemas *toolschema.Config, tool string, entry toolschema.Entry) *toolschema.Config {
	tools := maps.Clone(schemas.Tools)
	tools[tool] = entry
	return toolschema.ConfigFromEntries(tools)
}

func TestHTTPArgumentTableRefusesEveryUndeclaredArgument(t *testing.T) {
	rows, schemas, tool := shippedHTTPArgumentInputs(t)
	entry := schemas.Tools[tool]
	if len(entry.Egress) == 0 {
		t.Fatalf("%s declares no egress", tool)
	}
	for key := range entry.Egress {
		mutated := entry
		mutated.Egress = maps.Clone(entry.Egress)
		delete(mutated.Egress, key)
		if _, _, err := httpArgumentTable(rows, withEntry(schemas, tool, mutated)); err == nil {
			t.Errorf("argument %s without a declaration was accepted", key)
		}
	}
}

func TestHTTPArgumentTableChecksEveryCondition(t *testing.T) {
	rows, schemas, tool := shippedHTTPArgumentInputs(t)
	entry := schemas.Tools[tool]
	for key, decl := range entry.Egress {
		if decl.When == nil {
			continue
		}
		var siblingNames []string
		for name := range entry.Egress {
			if strings.HasPrefix(name, strings.TrimSuffix(key, lastSegment(key))) {
				siblingNames = append(siblingNames, lastSegment(name))
			}
		}
		mutations := []toolschema.EgressCondition{
			{Sibling: strings.Join(siblingNames, "_"), Equals: decl.When.Equals},
		}
		if decl.When.Equals != "" {
			mutations = append(mutations, toolschema.EgressCondition{Sibling: decl.When.Sibling, Equals: strings.Join(siblingNames, "_")})
		}
		for _, when := range mutations {
			mutated := entry
			mutated.Egress = maps.Clone(entry.Egress)
			changed := decl
			changed.When = &when
			mutated.Egress[key] = changed
			if _, _, err := httpArgumentTable(rows, withEntry(schemas, tool, mutated)); err == nil {
				t.Errorf("argument %s accepted condition %+v", key, when)
			}
		}
	}
}

func lastSegment(key string) string {
	return key[strings.LastIndex(key, ".")+1:]
}

func TestHTTPArgumentTableRefusesDeclarationsOnOtherTools(t *testing.T) {
	rows, schemas, tool := shippedHTTPArgumentInputs(t)
	for name, entry := range schemas.Tools {
		if name == tool {
			continue
		}
		mutated := entry
		mutated.Egress = map[string]toolschema.ArgumentEgress{"argument": {}}
		if _, _, err := httpArgumentTable(rows, withEntry(schemas, name, mutated)); err == nil {
			t.Errorf("%s: egress declaration accepted on a tool without the surface", name)
		}
	}
}

func TestHTTPArgumentTableNeedsOneSurfaceToolWithSchema(t *testing.T) {
	rows, schemas, tool := shippedHTTPArgumentInputs(t)
	var without, doubled []nativemanifest.ToolContractRow
	for _, row := range rows {
		if row.Tool != tool {
			without = append(without, row)
			continue
		}
		doubled = append(doubled, row, row)
	}
	for _, mutated := range [][]nativemanifest.ToolContractRow{without, doubled} {
		if _, _, err := httpArgumentTable(mutated, schemas); err == nil {
			t.Errorf("%d rows for %s accepted", len(mutated)-len(without), tool)
		}
	}
	missing := maps.Clone(schemas.Tools)
	delete(missing, tool)
	if _, _, err := httpArgumentTable(rows, toolschema.ConfigFromEntries(missing)); err == nil {
		t.Errorf("%s without a schema accepted", tool)
	}
}
