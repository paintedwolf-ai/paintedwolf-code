package filekind

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
)

func TestGrammarSupportFollowsTheCatalog(t *testing.T) {
	rawCatalog, err := config.ReadEmbedded(config.GrammarSupport)
	if err != nil {
		t.Fatalf("read embedded grammar support catalog: %v", err)
	}
	var doc struct {
		Grammars []grammarSupport `yaml:"grammars"`
	}
	if err := config.DecodeYAML(rawCatalog, &doc); err != nil {
		t.Fatalf("decode embedded grammar support catalog: %v", err)
	}
	if len(doc.Grammars) == 0 {
		t.Fatal("embedded grammar support catalog is empty")
	}

	supported := SupportedLanguages()
	if !slices.IsSorted(supported) {
		t.Fatalf("supported languages are not sorted: %v", supported)
	}
	wantStructural := 0
	for _, entry := range doc.Grammars {
		if entry.StructuralNavigation {
			wantStructural++
		}
		if slices.Contains(supported, entry.Name) != entry.StructuralNavigation {
			t.Fatalf("%s structural navigation = %v, roster disagrees", entry.Name, entry.StructuralNavigation)
		}
		if EmbedsScripts(entry.Name) != entry.EmbeddedScripts {
			t.Fatalf("%s embedded scripts = %v, lookup disagrees", entry.Name, entry.EmbeddedScripts)
		}
	}
	if len(supported) != wantStructural {
		t.Fatalf("SupportedLanguages count = %d, want %d from embedded catalog", len(supported), wantStructural)
	}
	if EmbedsScripts("") || slices.Contains(supported, "") {
		t.Fatal("an unnamed grammar has support")
	}
	whole := func(config.Rel) ([]byte, error) {
		return []byte("grammars: [{name: go, structural_navigation: true}]\n"), nil
	}
	if _, err := loadGrammarSupport(whole); err != nil {
		t.Fatalf("complete catalog refused: %v", err)
	}
	for name, raw := range map[string]string{
		"unregistered": "grammars: [{name: not-a-grammar, structural_navigation: true}]\n",
		"repeated":     "grammars: [{name: go, structural_navigation: true}, {name: go, embedded_scripts: true}]\n",
		"no support":   "grammars: [{name: go}]\n",
		"field":        "grammars: [{name: go, structural_navigation: true, other: true}]\n",
	} {
		read := func(config.Rel) ([]byte, error) { return []byte(raw), nil }
		if _, err := loadGrammarSupport(read); err == nil {
			t.Fatalf("%s catalog accepted", name)
		}
	}
}
