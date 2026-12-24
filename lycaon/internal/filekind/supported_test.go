package filekind

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
)

func TestGrammarSupportFollowsTheCatalog(t *testing.T) {
	supported := SupportedLanguages()
	if !slices.IsSorted(supported) {
		t.Fatalf("supported languages are not sorted: %v", supported)
	}
	for _, entry := range supportCatalog() {
		if slices.Contains(supported, entry.Name) != entry.StructuralNavigation {
			t.Fatalf("%s structural navigation = %v, roster disagrees", entry.Name, entry.StructuralNavigation)
		}
		if EmbedsScripts(entry.Name) != entry.EmbeddedScripts {
			t.Fatalf("%s embedded scripts = %v, lookup disagrees", entry.Name, entry.EmbeddedScripts)
		}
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
