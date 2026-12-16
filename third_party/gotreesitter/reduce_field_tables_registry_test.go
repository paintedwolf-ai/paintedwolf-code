package gotreesitter_test

import (
	"fmt"
	"strings"
	"testing"

	gts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Every registered grammar builds its reduce-field tables once for all of its
// Parsers, and those shared tables yield the trees and fields of tables built
// privately per Parser.
func TestReduceFieldTablesSharedAcrossRegisteredGrammars(t *testing.T) {
	t.Cleanup(func() { grammars.PurgeEmbeddedLanguageCache() })
	withPlans, withFields := 0, 0
	for _, entry := range grammars.AllLanguages() {
		lang := entry.Language()
		if lang == nil {
			t.Fatalf("%s: no language", entry.Name)
		}
		parsers := []*gts.Parser{gts.NewParser(lang), gts.NewParser(lang), gts.NewParser(lang)}
		presence, plans := gts.ReduceFieldTableHeads(parsers[0])
		for _, p := range parsers[1:] {
			if gotPresence, gotPlans := gts.ReduceFieldTableHeads(p); gotPresence != presence || gotPlans != plans {
				t.Fatalf("%s: reduce-field tables rebuilt per parser", entry.Name)
			}
		}
		if !gts.ReduceFieldTablesMatchFreshBuild(parsers[0]) {
			t.Fatalf("%s: shared reduce-field tables differ from an independent build", entry.Name)
		}
		if plans != 0 {
			withPlans++
		}

		unshared := gts.NewParser(lang)
		gts.UseUnsharedReduceFieldTables(unshared)
		source := []byte(grammars.ParseSmokeSample(entry.Name))
		want := registryFieldTreeDump(entry, unshared, lang, source)
		if got := registryFieldTreeDump(entry, parsers[0], lang, source); got != want {
			t.Fatalf("%s: shared reduce-field tables changed the tree\nshared:\n%s\nprivate:\n%s", entry.Name, got, want)
		}
		if hasField(want) {
			withFields++
		}
	}
	if withPlans == 0 || withFields == 0 {
		t.Fatalf("%d grammars had reduce-field plans and %d smoke trees had fields; the comparison proves nothing", withPlans, withFields)
	}
}

func registryFieldTreeDump(entry grammars.LangEntry, p *gts.Parser, lang *gts.Language, source []byte) (dump string) {
	defer func() {
		if r := recover(); r != nil {
			dump = fmt.Sprintf("panic: %v", r)
		}
	}()
	var tree *gts.Tree
	var err error
	if entry.TokenSourceFactory != nil {
		tree, err = p.ParseWithTokenSource(source, entry.TokenSourceFactory(source, lang))
	} else {
		tree, err = p.Parse(source)
	}
	if err != nil {
		return "error: " + err.Error()
	}
	if tree == nil {
		return "no tree"
	}
	defer tree.Release()
	return gts.FieldTreeDump(tree, lang)
}

// hasField reports whether a FieldTreeDump names a field on any node; an
// unnamed node's line starts with its quoted type.
func hasField(dump string) bool {
	for _, line := range strings.Split(dump, "\n") {
		if trimmed := strings.TrimLeft(line, " "); trimmed != "" && !strings.HasPrefix(trimmed, "\"") {
			return true
		}
	}
	return false
}
