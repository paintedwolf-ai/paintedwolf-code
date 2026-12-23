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
	for name, raw := range map[string]string{
		"unregistered": "grammars: [{name: not-a-grammar, structural_navigation: true, comments: [comment]}]\n",
		"repeated":     "grammars: [{name: go, structural_navigation: true, comments: [comment]}, {name: go, embedded_scripts: true}]\n",
		"no comments":  "grammars: [{name: go, structural_navigation: true}]\n",
		"no support":   "grammars: [{name: go}]\n",
		"field":        "grammars: [{name: go, structural_navigation: true, comments: [comment], other: true}]\n",
	} {
		read := func(config.Rel) ([]byte, error) { return []byte(raw), nil }
		if _, err := loadGrammarSupport(read); err == nil {
			t.Fatalf("%s catalog accepted", name)
		}
	}
}

func TestEmbeddedElementsResolveInTheirHostGrammarOnly(t *testing.T) {
	declared := 0
	for _, entry := range supportCatalog() {
		for _, spec := range entry.EmbeddedElements {
			declared++
			if got, ok := EmbeddedElement(entry.Name, spec.ElementKind); !ok || got != spec {
				t.Errorf("%s %s = %+v, %v; want %+v", entry.Name, spec.ElementKind, got, ok, spec)
			}
			if _, ok := EmbeddedElement("go", spec.ElementKind); ok {
				t.Errorf("go hosts %s", spec.ElementKind)
			}
		}
	}
	if declared == 0 {
		t.Error("the catalog declares no embedded element")
	}
}
