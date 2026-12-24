package main

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func shippedConditionKindEntries(t *testing.T) (toolschema.Entry, toolschema.Entry) {
	t.Helper()
	read := func(name string) toolschema.Entry {
		data, err := config.Read(config.ToolSchemasDir.Join(name + ".yaml"))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		entry, err := toolschema.ParseEntry(name, data)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		return entry
	}
	return read("wait"), read("watch")
}

func withoutKind(entry toolschema.Entry, kind string) toolschema.Entry {
	entry.ConditionKinds = maps.Clone(entry.ConditionKinds)
	delete(entry.ConditionKinds, kind)
	return entry
}

func TestConditionKindTableCoversEveryEnumeratedKindOnce(t *testing.T) {
	wait, watch := shippedConditionKindEntries(t)
	table, err := buildConditionKindTable(wait, watch)
	if err != nil {
		t.Fatalf("build shipped table: %v", err)
	}
	waitEnum := toolschema.ConditionKindEnum(wait.Schema)
	watchEnum := toolschema.ConditionKindEnum(watch.Schema)
	for _, row := range table.Rows {
		if row.Wait != slices.Contains(waitEnum, row.Name) || row.Watch != slices.Contains(watchEnum, row.Name) {
			t.Errorf("%s: membership wait=%v watch=%v disagrees with the schema enums", row.Name, row.Wait, row.Watch)
		}
	}
	if len(table.Rows) != len(unionOf(waitEnum, watchEnum)) {
		t.Fatalf("table has %d kinds, schemas enumerate %d", len(table.Rows), len(unionOf(waitEnum, watchEnum)))
	}

	for _, row := range table.Rows {
		w, wt := wait, watch
		if _, ok := wait.ConditionKinds[row.Name]; ok {
			w = withoutKind(wait, row.Name)
		} else {
			wt = withoutKind(watch, row.Name)
		}
		if _, err := buildConditionKindTable(w, wt); err == nil || !strings.Contains(err.Error(), row.Name) {
			t.Errorf("%s: an undeclared kind built a table (err %v)", row.Name, err)
		}
		if row.Wait && row.Watch {
			dup := wait
			dup.ConditionKinds = maps.Clone(wait.ConditionKinds)
			dup.ConditionKinds[row.Name] = watch.ConditionKinds[row.Name]
			if _, err := buildConditionKindTable(dup, watch); err == nil {
				t.Errorf("%s: a kind declared in both schemas built a table", row.Name)
			}
		}
	}
}

func TestConditionKindArgumentsExistInEverySchemaThatEnumeratesTheKind(t *testing.T) {
	wait, watch := shippedConditionKindEntries(t)
	table, err := buildConditionKindTable(wait, watch)
	if err != nil {
		t.Fatalf("build shipped table: %v", err)
	}
	for _, row := range table.Rows {
		if !row.Wait || !row.Watch || len(row.Decl.Arguments) == 0 {
			continue
		}
		_, watchDeclares := watch.ConditionKinds[row.Name]
		for _, arg := range row.Decl.Arguments {
			w, wt := wait, watch
			if watchDeclares {
				w.Schema = withoutConditionArgument(wait.Schema, arg)
			} else {
				wt.Schema = withoutConditionArgument(watch.Schema, arg)
			}
			if _, err := buildConditionKindTable(w, wt); err == nil || !strings.Contains(err.Error(), arg) {
				t.Errorf("%s: argument %s missing from the other schema built a table (err %v)", row.Name, arg, err)
			}
		}
	}
}

func TestConditionKindWireEnumsFollowTheTable(t *testing.T) {
	wait, watch := shippedConditionKindEntries(t)
	table, err := buildConditionKindTable(wait, watch)
	if err != nil {
		t.Fatalf("build shipped table: %v", err)
	}
	enums := table.wireConditionKindEnums()
	if !slices.Equal(enums[0].values, toolschema.ConditionKindEnum(watch.Schema)) {
		t.Errorf("WatchConditionKind %v, watch enum %v", enums[0].values, toolschema.ConditionKindEnum(watch.Schema))
	}
	for _, row := range table.Rows {
		want := row.Watch && row.Decl.Standing && row.Decl.SourceBacked
		if got := slices.Contains(enums[1].values, row.Name); got != want {
			t.Errorf("%s: gate kind %v, want %v", row.Name, got, want)
		}
	}
	api := string(renderConditionKindsAPIGo(table))
	openapi := string(renderConditionKindsOpenAPI(table))
	for _, e := range enums {
		for _, v := range e.values {
			if !strings.Contains(api, e.name+goIdentSuffix(v)+" "+e.name+" = \""+v+"\"") {
				t.Errorf("pkg/api output lacks %s %q", e.name, v)
			}
			if !strings.Contains(openapi, "        - "+v+"\n") {
				t.Errorf("OpenAPI output lacks %q", v)
			}
		}
	}
}

func unionOf(a, b []string) []string {
	out := slices.Clone(a)
	for _, v := range b {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// withoutConditionArgument returns a copy of schema whose conditions items no
// longer declare arg.
func withoutConditionArgument(schema map[string]any, arg string) map[string]any {
	out := maps.Clone(schema)
	props := maps.Clone(out["properties"].(map[string]any))
	conditions := maps.Clone(props["conditions"].(map[string]any))
	items := maps.Clone(conditions["items"].(map[string]any))
	itemProps := maps.Clone(items["properties"].(map[string]any))
	delete(itemProps, arg)
	items["properties"] = itemProps
	conditions["items"] = items
	props["conditions"] = conditions
	out["properties"] = props
	return out
}
