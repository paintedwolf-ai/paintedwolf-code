package recordrelations

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func platformCatalog(t *testing.T) map[string]map[string]any {
	t.Helper()
	data, err := config.Read(config.RecordRelations)
	testutil.FailErr(t, "read catalog", err)
	var raw struct {
		Relations map[string]map[string]any `yaml:"relations"`
	}
	testutil.FailErr(t, "decode catalog", yaml.Unmarshal(data, &raw))
	return raw.Relations
}

func reparse(t *testing.T, relations map[string]map[string]any) error {
	t.Helper()
	data, err := yaml.Marshal(map[string]any{"relations": relations})
	testutil.FailErr(t, "marshal", err)
	_, err = Parse(data)
	return err
}

// Every catalog field is required on every entry, and no entry has anywhere
// to name a tool, a profile or a model.
func TestEveryEntryIsFullySet(t *testing.T) {
	if _, err := Load(); err != nil {
		t.Fatalf("platform catalog: %v", err)
	}
	for name := range platformCatalog(t) {
		for _, field := range []string{"database", "kind", "owner", "evidence", "untrusted", "persistable", "completeness"} {
			relations := platformCatalog(t)
			delete(relations[name], field)
			if reparse(t, relations) == nil {
				t.Errorf("%s accepted without %s", name, field)
			}
		}
		relations := platformCatalog(t)
		withoutAccounting(relations[name])
		if reparse(t, relations) == nil {
			t.Errorf("%s accepted without fields, result_untyped_until or reader", name)
		}
		for _, state := range []map[string]any{{"reader": "none"}, {"result_untyped_until": "SD10"}} {
			relations := platformCatalog(t)
			for k, v := range state {
				if _, ok := relations[name][k]; ok {
					continue
				}
				relations[name][k] = v
				if reparse(t, relations) == nil {
					t.Errorf("%s accepted a second accounting state %s", name, k)
				}
			}
		}
		for _, field := range []string{"tool", "tools", "profile", "profiles", "model", "models"} {
			relations := platformCatalog(t)
			relations[name][field] = name
			if reparse(t, relations) == nil {
				t.Errorf("%s accepted a %s field", name, field)
			}
		}
	}
}

func TestClosedVocabularies(t *testing.T) {
	for name, entry := range platformCatalog(t) {
		fields, _ := entry["fields"].([]any)
		for i := range fields {
			relations := platformCatalog(t)
			field := relations[name]["fields"].([]any)[i].(map[string]any)
			delete(field, "column")
			field["drop"] = "sixth"
			if reparse(t, relations) == nil {
				t.Errorf("%s accepted a drop outside its closed set", name)
			}
		}
	}
	for _, field := range []string{"kind", "database", "completeness", "result_untyped_until", "reader"} {
		for name := range platformCatalog(t) {
			relations := platformCatalog(t)
			if field == "result_untyped_until" || field == "reader" {
				withoutAccounting(relations[name])
			}
			relations[name][field] = "sixth"
			if reparse(t, relations) == nil {
				t.Errorf("%s accepted %s outside its closed set", name, field)
			}
		}
	}
}

// withoutAccounting removes the entry's statement of how its reader's result
// is accounted.
func withoutAccounting(entry map[string]any) {
	for _, k := range []string{"fields", "result_untyped_until", "reader"} {
		delete(entry, k)
	}
}

func compiledTables() map[Name]Table {
	out := map[Name]Table{}
	for _, r := range compiled {
		t := Table{Database: r.Database}
		for _, c := range r.Columns {
			t.Columns = append(t.Columns, Column{Name: c, Type: "TEXT"})
		}
		for _, c := range r.Arguments {
			t.Columns = append(t.Columns, Column{Name: c, Type: "TEXT", Hidden: true})
		}
		out[r.Name] = t
	}
	return out
}

func compiledVocabulary() Vocabulary {
	v := Vocabulary{Owners: map[string]bool{}, EvidenceKinds: map[string]bool{}}
	for _, r := range compiled {
		v.Owners[r.Owner] = true
		v.EvidenceKinds[r.Evidence.Kind] = true
	}
	return v
}

// Catalog entry, DDL and generation close over one name: removing or adding
// a relation on any side, or moving it to another database, is refused.
func TestCatalogDDLAndGenerationClose(t *testing.T) {
	catalog, err := Load()
	testutil.FailErr(t, "load", err)
	closed, err := Close(catalog, compiledTables(), compiledVocabulary())
	if err != nil {
		t.Fatalf("catalog does not close over its generation: %v", err)
	}
	if !slices.EqualFunc(closed, compiled, func(a, b Relation) bool {
		return a.Name == b.Name && slices.Equal(a.Columns, b.Columns) && slices.Equal(a.Arguments, b.Arguments)
	}) {
		t.Fatal("closure differs from the compiled catalog")
	}
	testutil.FailErr(t, "verify", Verify(compiledTables()))
	for _, r := range compiled {
		tables := compiledTables()
		delete(tables, r.Name)
		if _, err := Close(catalog, tables, compiledVocabulary()); err == nil {
			t.Errorf("closed without DDL for %s", r.Name)
		}
		if Verify(tables) == nil {
			t.Errorf("verified without DDL for %s", r.Name)
		}
		tables = compiledTables()
		moved := tables[r.Name]
		moved.Database = map[Database]Database{RootDatabase: RecordsDatabase, RecordsDatabase: RootDatabase}[moved.Database]
		tables[r.Name] = moved
		if _, err := Close(catalog, tables, compiledVocabulary()); err == nil {
			t.Errorf("closed with %s in the wrong database", r.Name)
		}
		tables = compiledTables()
		renamed := tables[r.Name]
		renamed.Columns = slices.Clone(renamed.Columns)
		renamed.Columns[0].Name += "_renamed"
		tables[r.Name] = renamed
		if Verify(tables) == nil {
			t.Errorf("verified %s with a renamed column", r.Name)
		}
		vocab := compiledVocabulary()
		delete(vocab.Owners, r.Owner)
		if _, err := Close(catalog, compiledTables(), vocab); err == nil {
			t.Errorf("closed %s with an unknown owner", r.Name)
		}
	}
	tables := compiledTables()
	tables["unlisted"] = Table{Database: RecordsDatabase, Columns: []Column{{Name: "x", Type: "TEXT"}}}
	if _, err := Close(catalog, tables, compiledVocabulary()); err == nil {
		t.Error("closed with a DDL relation that has no entry")
	}
}

// A role names only a declared column.
func TestRolesNameDeclaredColumns(t *testing.T) {
	catalog, err := Load()
	testutil.FailErr(t, "load", err)
	for _, name := range catalog.Names() {
		e := catalog.Relations[name]
		e.Untrusted = append(slices.Clone(e.Untrusted), "undeclared")
		mutated := Catalog{Relations: map[Name]Entry{}}
		for k, v := range catalog.Relations {
			mutated.Relations[k] = v
		}
		mutated.Relations[name] = e
		if _, err := Close(mutated, compiledTables(), compiledVocabulary()); err == nil {
			t.Errorf("%s closed with an undeclared untrusted column", name)
		}
	}
}

func TestGrantsRowValidatesStateOnRead(t *testing.T) {
	valid := &Readers{
		Grants: func(context.Context, Request) ([]GrantsRow, []Incomplete, error) {
			return []GrantsRow{{Name: "network", State: "granted"}}, nil, nil
		},
	}
	if _, _, err := valid.ReadRows(t.Context(), Grants, Request{}); err != nil {
		t.Fatalf("valid grant state rejected: %v", err)
	}
	invalid := &Readers{
		Grants: func(context.Context, Request) ([]GrantsRow, []Incomplete, error) {
			return []GrantsRow{{Name: "network", State: "not-a-state"}}, nil, nil
		},
	}
	if _, _, err := invalid.ReadRows(t.Context(), Grants, Request{}); err == nil {
		t.Fatal("unlisted grant state was accepted")
	}
}
